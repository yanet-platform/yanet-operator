/*
Copyright 2023-2026 YANDEX LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/configsnapshot"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileSharedServicesAggregatesInstallationsAndPrunesOwnedOrphans(t *testing.T) {
	config := &yanetv1alpha1.YanetConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "YanetConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name: yanetv1alpha1.YanetConfigName,
			UID:  types.UID("config-uid"),
		},
		Spec: minimalConfig(),
	}
	numa := int32(3)
	config.Spec.Components.Controlplane.Numa = &numa
	config.Spec.Components.Dataplane.Sidecars = []yanetv1alpha1.SidecarSpec{
		{Name: "netlink-dataplane-sidecar",
			Image: yanetv1alpha1.ImageRef{Name: "netlink-dataplane-sidecar", Tag: "v1"},
		},
	}
	config.Spec.BoxTypes[0].Components.Dataplane.Sidecars = map[string]yanetv1alpha1.BoxDataplaneSidecar{
		"netlink-dataplane-sidecar": {},
	}
	config.Spec.Components.Operators = []yanetv1alpha1.OperatorSpec{{
		Name: "route",
		Containers: []yanetv1alpha1.OperatorContainer{{
			Name:  "route",
			Image: yanetv1alpha1.ImageRef{Name: "route", Tag: "v1"},
		}},
	}}
	config.Spec.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{"route": {}}
	disabled := false
	installations := []client.Object{
		&yanetv1alpha1.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "yanet"},
			Spec: yanetv1alpha1.YanetSpec{
				BoxType:      "release",
				NodeSelector: map[string]string{"pool": "first"},
				Enabled:      &disabled,
			},
		},
		&yanetv1alpha1.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "yanet"},
			Spec: yanetv1alpha1.YanetSpec{
				BoxType:      "release",
				NodeSelector: map[string]string{"pool": "second"},
			},
		},
	}
	owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
	stale := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "stale",
			Namespace:       "yanet",
			Labels:          map[string]string{manifests.LabelSharedService: "true"},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "stale"},
			Ports:    []corev1.ServicePort{{Name: "grpc", Port: 8080}},
		},
	}
	foreign := stale.DeepCopy()
	foreign.Name = "foreign"
	foreign.OwnerReferences = nil
	objects := []client.Object{
		config,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "node-a", Labels: map[string]string{
				"pool": "first",
			},
		}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "node-b", Labels: map[string]string{
				"pool": "second",
			},
		}},
		stale,
		foreign,
	}
	objects = append(objects, installations...)
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &YanetConfigReconciler{Client: cl, Scheme: scheme}

	if err := r.reconcileSharedServices(context.Background(), config, silentLogger()); err != nil {
		t.Fatalf("reconcileSharedServices: %v", err)
	}

	services := &corev1.ServiceList{}
	if err := cl.List(context.Background(), services, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Services: %v", err)
	}
	var managedNames []string
	for index := range services.Items {
		service := &services.Items[index]
		if metav1.IsControlledBy(service, config) {
			managedNames = append(managedNames, service.Name)
			if service.Spec.InternalTrafficPolicy == nil ||
				*service.Spec.InternalTrafficPolicy != corev1.ServiceInternalTrafficPolicyLocal {
				t.Errorf("Service %s must use internalTrafficPolicy=Local", service.Name)
			}
			if _, installationScoped := service.Spec.Selector[manifests.LabelYanet]; installationScoped {
				t.Errorf("shared Service %s selector contains installation identity: %v", service.Name, service.Spec.Selector)
			}
		}
	}
	sort.Strings(managedNames)
	wantNames := []string{
		"yanet-release-controlplane-numa0",
		"yanet-release-controlplane-numa1",
		"yanet-release-controlplane-numa2",
		"yanet-release-netlink-dataplane-sidecar",
		"yanet-release-route",
	}
	if !reflect.DeepEqual(managedNames, wantNames) {
		t.Fatalf("unexpected shared Services: got %v want %v", managedNames, wantNames)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: stale.Name, Namespace: stale.Namespace}, &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Errorf("owned orphan Service must be pruned, got %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: foreign.Name, Namespace: foreign.Namespace}, &corev1.Service{}); err != nil {
		t.Errorf("foreign Service must not be pruned: %v", err)
	}
}

func TestReconcileSharedServicesConvergesValidPlansWithoutPruningOnPlanError(t *testing.T) {
	config := &yanetv1alpha1.YanetConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "YanetConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name: yanetv1alpha1.YanetConfigName,
			UID:  types.UID("config-uid"),
		},
		Spec: minimalConfig(),
	}
	owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
	stale := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:      "previously-valid",
		Namespace: "broken",
		Labels: map[string]string{
			manifests.LabelSharedService: "true",
			manifests.LabelBoxType:       "missing",
		},
		OwnerReferences: []metav1.OwnerReference{owner},
	}}
	unrelatedStale := stale.DeepCopy()
	unrelatedStale.Name = "unrelated-stale"
	unrelatedStale.Namespace = "unrelated"
	unrelatedStale.Labels[manifests.LabelBoxType] = "release"
	valid := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "valid", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
	}
	invalid := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "broken"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "missing"},
	}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(config, stale, unrelatedStale, valid, invalid).
		Build()
	r := &YanetConfigReconciler{Client: cl, Scheme: scheme}

	if err := r.reconcileSharedServices(context.Background(), config, silentLogger()); err == nil {
		t.Fatal("invalid installation must still report its planning error")
	}
	if err := cl.Get(context.Background(), client.ObjectKey{
		Name: "yanet-release-controlplane-numa0", Namespace: "yanet",
	}, &corev1.Service{}); err != nil {
		t.Fatalf("valid installation Service did not converge: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(stale), &corev1.Service{}); err != nil {
		t.Fatalf("planning error must suppress destructive pruning: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(unrelatedStale), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("planning error must not suppress unrelated pruning, got %v", err)
	}
}

func TestYanetConfigReconcileStopPreservesSharedServices(t *testing.T) {
	config := &yanetv1alpha1.YanetConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "YanetConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name: yanetv1alpha1.YanetConfigName,
			UID:  types.UID("config-uid"),
		},
		Spec: minimalConfig(),
	}
	config.Spec.Stop = true
	owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "existing",
			Namespace:       "yanet",
			Labels:          map[string]string{manifests.LabelSharedService: "true"},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "existing"},
			Ports:    []corev1.ServicePort{{Name: "grpc", Port: 8080}},
		},
	}
	installation := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
	}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, existing, installation).Build()
	snapshot := &configsnapshot.Store{}
	r := &YanetConfigReconciler{Client: cl, Scheme: scheme, GlobalConfig: snapshot}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: config.Name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(existing), &corev1.Service{}); err != nil {
		t.Fatalf("global stop must preserve existing Services: %v", err)
	}
	generated := &corev1.ServiceList{}
	if err := cl.List(context.Background(), generated, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Services: %v", err)
	}
	if len(generated.Items) != 1 {
		t.Fatalf("global stop must not create Services, got %d", len(generated.Items))
	}
	if !snapshot.Stopped() {
		t.Fatal("global stop config was not published to the snapshot")
	}
}

func TestReconcileNoNodesReportsFallbackSharedService(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "edge", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType: "release", NodeSelector: map[string]string{"missing": "node"}, AutoSync: &autoSync,
		},
	}
	r, _ := makeReconcilerEnv(t, yanet)
	setConfig(t, r.Client, minimalConfig())

	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("reconcileYanet: %v", err)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(yanet), got); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	want := []string{"yanet-release-controlplane-numa0"}
	if !reflect.DeepEqual(got.Status.Services, want) {
		t.Fatalf("unexpected fallback Service status: got %v want %v", got.Status.Services, want)
	}
}

func TestValidateExclusiveNodesReportsOtherInstallation(t *testing.T) {
	current := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			NodeSelector: map[string]string{"pool": "edge"},
		},
	}
	other := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other-ns"},
		Spec: yanetv1alpha1.YanetSpec{
			NodeSelector: map[string]string{"zone": "a"},
		},
	}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-a", Labels: map[string]string{"pool": "edge", "zone": "a"},
	}}
	r, _ := makeReconcilerEnv(t, current, other)

	err := r.validateExclusiveNodes(context.Background(), current, []corev1.Node{node})
	if err == nil || !strings.Contains(err.Error(), "node node-a is also selected by Yanet other-ns/other") {
		t.Fatalf("expected node selection conflict, got %v", err)
	}
}

func TestValidateExclusiveNodesUsesDeterministicWinner(t *testing.T) {
	current := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "current", Namespace: "yanet",
			CreationTimestamp: metav1.NewTime(time.Unix(1, 0)),
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	other := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: "yanet",
			CreationTimestamp: metav1.NewTime(time.Unix(2, 0)),
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"zone": "a"}}}
	r, _ := makeReconcilerEnv(t, current, other)

	if err := r.validateExclusiveNodes(context.Background(), current, []corev1.Node{node}); err != nil {
		t.Fatalf("older installation must remain the deterministic winner: %v", err)
	}
	if err := r.validateExclusiveNodes(context.Background(), other, []corev1.Node{node}); err == nil {
		t.Fatal("newer installation must lose the deterministic node claim")
	}
}

func TestValidateExclusiveNodesKeepsExistingWorkloadOwner(t *testing.T) {
	controller := true
	current := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: "yanet", UID: "current-uid"},
		Spec:       yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	other := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "yanet", UID: "other-uid"},
		Spec:       yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	workload := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      "current-workload",
		Namespace: current.Namespace,
		Labels:    map[string]string{manifests.LabelNode: "node-a"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "Yanet",
			Name: current.Name, UID: current.UID, Controller: &controller,
		}},
	}}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"zone": "a"}}}
	r, _ := makeReconcilerEnv(t, current, other, workload)

	if err := r.validateExclusiveNodes(context.Background(), current, []corev1.Node{node}); err != nil {
		t.Fatalf("existing workload owner must keep its node claim: %v", err)
	}
	if err := r.validateExclusiveNodes(context.Background(), other, []corev1.Node{node}); err == nil {
		t.Fatal("installation without workloads must not displace the incumbent")
	}
}

func TestValidateExclusiveNodesPrunesDeterministicLoserWhenBothHaveWorkloads(t *testing.T) {
	controller := true
	current := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "current", Namespace: "yanet", UID: "current-uid",
			CreationTimestamp: metav1.NewTime(time.Unix(1, 0)),
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	other := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: "yanet", UID: "other-uid",
			CreationTimestamp: metav1.NewTime(time.Unix(2, 0)),
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	workload := func(name string, installation *yanetv1alpha1.Yanet) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{manifests.LabelNode: "node-a"}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: "node-a"}}},
		}, ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: installation.Namespace,
			Labels: map[string]string{
				manifests.LabelYanet: installation.Name,
				manifests.LabelNode:  "node-a",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "Yanet",
				Name: installation.Name, UID: installation.UID, Controller: &controller,
			}},
		}}
	}
	currentWorkload := workload("current-workload", current)
	otherWorkload := workload("other-workload", other)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"zone": "a"}}}
	r, _ := makeReconcilerEnv(t, current, other, currentWorkload, otherWorkload)

	if err := r.validateExclusiveNodes(context.Background(), current, []corev1.Node{node}); err != nil {
		t.Fatalf("deterministic winner must continue reconciling: %v", err)
	}
	err := r.validateExclusiveNodes(context.Background(), other, []corev1.Node{node})
	conflict, ok := err.(*nodeSelectionConflict)
	if !ok {
		t.Fatalf("deterministic loser must receive node conflict, got %T: %v", err, err)
	}
	if err := r.pruneConflictingDeployments(context.Background(), other, conflict, silentLogger()); err != nil {
		t.Fatalf("prune conflicting loser: %v", err)
	}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(otherWorkload), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("losing workload must be deleted, got %v", err)
	}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(currentWorkload), &appsv1.Deployment{}); err != nil {
		t.Fatalf("winning workload must remain: %v", err)
	}
}

func TestValidateExclusiveNodesWaitsForDeletingInstallation(t *testing.T) {
	controller := true
	now := metav1.Now()
	current := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "current", Namespace: "yanet", UID: "current-uid",
			CreationTimestamp: metav1.NewTime(time.Unix(1, 0)),
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	deleting := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "deleting", Namespace: "yanet", Finalizers: []string{yanetFinalizer},
			CreationTimestamp: metav1.NewTime(time.Unix(2, 0)), DeletionTimestamp: &now,
		},
		Spec: yanetv1alpha1.YanetSpec{NodeSelector: map[string]string{"zone": "a"}},
	}
	currentWorkload := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      "current-workload",
		Namespace: current.Namespace,
		Labels: map[string]string{
			manifests.LabelYanet: current.Name,
			manifests.LabelNode:  "node-a",
		},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "Yanet",
			Name: current.Name, UID: current.UID, Controller: &controller,
		}},
	}}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"zone": "a"}}}
	r, _ := makeReconcilerEnv(t, current, deleting, currentWorkload)

	err := r.validateExclusiveNodes(context.Background(), current, []corev1.Node{node})
	if err == nil {
		t.Fatal("replacement must wait until the deleting installation object is gone")
	}
	conflict := err.(*nodeSelectionConflict)
	if len(conflict.cleanupNodeNames) != 0 {
		t.Fatalf("temporary wait for deleting CR must not prune the current winner: %v", conflict.cleanupNodeNames)
	}
}

func TestYanetConfigReconcileIsolatesServiceApplyFailures(t *testing.T) {
	testContext := context.Background()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
		Spec:       minimalConfig(),
	}
	owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "yanet-release-controlplane-numa0", Namespace: "broken",
	}}
	protected := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "previous-service", Namespace: "broken",
		Labels: map[string]string{
			manifests.LabelSharedService: "true", manifests.LabelBoxType: "release",
		},
		OwnerReferences: []metav1.OwnerReference{owner},
	}}
	stale := protected.DeepCopy()
	stale.Namespace = "healthy"
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		config, foreign, protected, stale,
		&yanetv1alpha1.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "broken"},
			Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
		},
		&yanetv1alpha1.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "healthy"},
			Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
		},
	).Build()
	r := &YanetConfigReconciler{
		Client: cl, Scheme: scheme, GlobalConfig: &configsnapshot.Store{},
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err == nil {
		t.Fatal("foreign Service must produce a retryable reconciliation error")
	}
	if err := cl.Get(testContext, client.ObjectKey{
		Name: foreign.Name, Namespace: "healthy",
	}, &corev1.Service{}); err != nil {
		t.Fatalf("unrelated Service must still converge: %v", err)
	}
	if err := cl.Get(testContext, client.ObjectKeyFromObject(stale), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unrelated orphan must still be pruned: %v", err)
	}
	if err := cl.Get(testContext, client.ObjectKeyFromObject(protected), &corev1.Service{}); err != nil {
		t.Fatalf("failed scope must retain its previous Services: %v", err)
	}
	gotForeign := &corev1.Service{}
	if err := cl.Get(testContext, client.ObjectKeyFromObject(foreign), gotForeign); err != nil {
		t.Fatalf("foreign Service must remain: %v", err)
	}
	if metav1.GetControllerOf(gotForeign) != nil {
		t.Fatal("foreign Service was adopted")
	}
}

func TestYanetConfigReconcilePreservesAmbiguousServiceAcrossBoxTypes(t *testing.T) {
	testContext := context.Background()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
		Spec:       minimalConfig(),
	}
	for _, name := range []string{"b-c", "c"} {
		config.Spec.Components.Operators = append(config.Spec.Components.Operators, yanetv1alpha1.OperatorSpec{
			Name: name,
			Containers: []yanetv1alpha1.OperatorContainer{{
				Name: name, Image: yanetv1alpha1.ImageRef{Name: "operator", Tag: "v1"},
			}},
		})
	}
	config.Spec.BoxTypes[0].Name = "a"
	config.Spec.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{"b-c": {}}
	config.Spec.BoxTypes = append(config.Spec.BoxTypes, yanetv1alpha1.BoxType{
		Name: "a-b", Components: config.Spec.BoxTypes[0].Components,
		Operators: map[string]yanetv1alpha1.BoxOperator{"c": {}},
	})
	first := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "a"},
	}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, first).Build()
	r := &YanetConfigReconciler{
		Client: cl, Scheme: scheme, GlobalConfig: &configsnapshot.Store{},
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	key := client.ObjectKey{Name: "yanet-a-b-c", Namespace: "yanet"}
	previous := &corev1.Service{}
	if err := cl.Get(testContext, key, previous); err != nil {
		t.Fatalf("get initial Service: %v", err)
	}
	second := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "a-b"},
	}
	if err := cl.Create(testContext, second); err != nil {
		t.Fatalf("create colliding installation: %v", err)
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err == nil || !strings.Contains(err.Error(), "conflicting shared Service plans") {
		t.Fatalf("expected cross-box name collision, got %v", err)
	}
	current := &corev1.Service{}
	if err := cl.Get(testContext, key, current); err != nil {
		t.Fatalf("ambiguous Service must be preserved regardless of planning order: %v", err)
	}
	if current.Spec.Selector[manifests.LabelBoxType] != "a" || current.UID != previous.UID {
		t.Fatalf("ambiguous Service was replaced: %+v", current)
	}
}

func TestYanetConfigReconcilePruningChecksObservedServiceVersion(t *testing.T) {
	testContext := context.Background()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
		Spec:       minimalConfig(),
	}
	owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
	stale := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "stale", Namespace: "yanet", UID: "service-uid",
		Labels:          map[string]string{manifests.LabelSharedService: "true"},
		OwnerReferences: []metav1.OwnerReference{owner},
	}}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, stale).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				fresh := &corev1.Service{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
					return err
				}
				fresh.OwnerReferences = nil
				if err := c.Update(ctx, fresh); err != nil {
					return err
				}
				options := &client.DeleteOptions{}
				for _, option := range opts {
					option.ApplyToDelete(options)
				}
				if options.Preconditions != nil && options.Preconditions.UID != nil &&
					*options.Preconditions.UID == obj.GetUID() && options.Preconditions.ResourceVersion != nil &&
					*options.Preconditions.ResourceVersion == obj.GetResourceVersion() {
					// Model the API server rejecting deletion after the ownership update.
					return apierrors.NewConflict(schema.GroupResource{Resource: "services"}, obj.GetName(), errConflict("ownership changed"))
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &YanetConfigReconciler{
		Client: cl, Scheme: scheme, GlobalConfig: &configsnapshot.Store{},
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err == nil {
		t.Fatal("stale ownership check must result in a retry, not deletion")
	}
	if err := cl.Get(testContext, client.ObjectKeyFromObject(stale), &corev1.Service{}); err != nil {
		t.Fatalf("Service whose ownership changed during pruning must remain: %v", err)
	}
}

func TestYanetConfigReconcileScopesNUMAByNamespaceBoxIndependentlyOfNodes(t *testing.T) {
	testContext := context.Background()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
		Spec:       minimalConfig(),
	}
	config.Spec.Components.Operators = []yanetv1alpha1.OperatorSpec{{
		Name: "route", Containers: []yanetv1alpha1.OperatorContainer{{
			Name: "route", Image: yanetv1alpha1.ImageRef{Name: "route", Tag: "v1"},
		}},
	}}
	config.Spec.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{"route": {}}
	numa := int32(2)
	config.Spec.Components.Controlplane.Numa = &numa
	config.Spec.BoxTypes = append(config.Spec.BoxTypes, yanetv1alpha1.BoxType{
		Name: "other", Components: config.Spec.BoxTypes[0].Components,
	})
	selected := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "selected", Labels: map[string]string{"pool": ""},
	}}
	missingLabel := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "missing-label",
	}}
	objects := []client.Object{config, selected, missingLabel}
	for _, installation := range []struct {
		namespace string
		name      string
		box       string
		selector  map[string]string
	}{
		{namespace: "left", name: "release", box: "release", selector: map[string]string{"pool": ""}},
		{namespace: "right", name: "release", box: "release"},
		{namespace: "left", name: "other", box: "other", selector: map[string]string{"absent": "node"}},
	} {
		objects = append(objects, &yanetv1alpha1.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: installation.name, Namespace: installation.namespace},
			Spec: yanetv1alpha1.YanetSpec{
				BoxType: installation.box, NodeSelector: installation.selector,
			},
		})
	}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &YanetConfigReconciler{
		Client: cl, Scheme: scheme, GlobalConfig: &configsnapshot.Store{},
	}
	assertServices := func(want []string) {
		t.Helper()
		services := &corev1.ServiceList{}
		if err := cl.List(testContext, services); err != nil {
			t.Fatalf("list Services: %v", err)
		}
		var names []string
		for _, service := range services.Items {
			names = append(names, service.Namespace+"/"+service.Name)
			if !metav1.IsControlledBy(&service, config) {
				t.Errorf("Service %s must be owned by the config singleton", service.Name)
			}
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("unexpected namespace/box/NUMA Service scopes: got %v, want %v", names, want)
		}
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	wantServices := []string{
		"left/yanet-other-controlplane-numa0",
		"left/yanet-other-controlplane-numa1",
		"left/yanet-release-controlplane-numa0",
		"left/yanet-release-controlplane-numa1",
		"left/yanet-release-route",
		"right/yanet-release-controlplane-numa0",
		"right/yanet-release-controlplane-numa1",
		"right/yanet-release-route",
	}
	assertServices(wantServices)
	if err := cl.Delete(testContext, selected); err != nil {
		t.Fatalf("delete selected node: %v", err)
	}
	if _, err := r.Reconcile(testContext, ctrl.Request{}); err != nil {
		t.Fatalf("reconcile after node deletion: %v", err)
	}
	assertServices(wantServices)
}

func TestYanetConfigReconcileHonorsStopPublishedBeforeServiceWrite(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
				Spec:       minimalConfig(),
			}
			owner := *metav1.NewControllerRef(config, yanetv1alpha1.GroupVersion.WithKind("YanetConfig"))
			objects := []client.Object{config}
			if operation != "create" {
				objects = append(objects, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
					Name: "yanet-release-controlplane-numa0", Namespace: "yanet",
					Labels:          map[string]string{manifests.LabelSharedService: "true"},
					OwnerReferences: []metav1.OwnerReference{owner},
				}})
			}
			if operation != "delete" {
				objects = append(objects, &yanetv1alpha1.Yanet{
					ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "yanet"},
					Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
				})
			}
			snapshot := &configsnapshot.Store{}
			publishStop := func() {
				spec, _ := snapshot.Get()
				spec.Stop = true
				snapshot.Set(spec)
			}
			writes := 0
			scheme := testScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						err := c.Get(ctx, key, obj, opts...)
						if _, ok := obj.(*corev1.Service); ok {
							publishStop()
						}
						return err
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						err := c.List(ctx, list, opts...)
						if _, ok := list.(*corev1.ServiceList); ok && operation == "delete" {
							publishStop()
						}
						return err
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						writes++
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						writes++
						return c.Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						writes++
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &YanetConfigReconciler{Client: cl, Scheme: scheme, GlobalConfig: snapshot}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if writes != 0 {
				t.Fatalf("stop published during Service read must prevent %s; got %d writes", operation, writes)
			}
		})
	}
}

func TestYanetConfigReconcileKeepsDeclaredNetlinkServiceWhenDisabled(t *testing.T) {
	configuredNuma := int32(2)
	threeNuma := int32(3)
	for _, tt := range []struct {
		name       string
		numa       *int32
		boxEnabled bool
		wantNuma   int
	}{
		{name: "three configured domains", numa: &threeNuma, boxEnabled: true, wantNuma: 3},
		{name: "configured NUMA and disabled box sidecar", numa: &configuredNuma, wantNuma: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testContext := context.Background()
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName, UID: "config-uid"},
				Spec:       minimalConfig(),
			}
			config.Spec.Components.Controlplane.Numa = tt.numa
			config.Spec.Components.Controlplane.DisabledNuma = []int32{0}
			config.Spec.Components.Dataplane.Sidecars = []yanetv1alpha1.SidecarSpec{
				{Name: "netlink-dataplane-sidecar",
					Image: yanetv1alpha1.ImageRef{Name: "netlink", Tag: "v1"},
				},
			}
			config.Spec.BoxTypes[0].Components.Dataplane.Sidecars = map[string]yanetv1alpha1.BoxDataplaneSidecar{
				"netlink-dataplane-sidecar": {Enabled: &tt.boxEnabled},
			}
			enabled := true
			installation := &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "yanet"},
				Spec: yanetv1alpha1.YanetSpec{
					BoxType: "release",
					Components: &yanetv1alpha1.YanetComponentsOverride{
						Controlplane: &yanetv1alpha1.YanetControlplaneOverride{DisabledNuma: []int32{1}},
						Dataplane: &yanetv1alpha1.YanetDataplaneOverride{
							Sidecars: map[string]yanetv1alpha1.YanetContainerOverride{
								"netlink-dataplane-sidecar": {Enabled: &enabled},
							},
						},
					},
				},
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "test-node",
			}}
			scheme := testScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, installation, node).Build()
			r := &YanetConfigReconciler{
				Client: cl, Scheme: scheme, GlobalConfig: &configsnapshot.Store{},
			}
			reconcile := func() {
				t.Helper()
				if _, err := r.Reconcile(testContext, ctrl.Request{}); err != nil {
					t.Fatalf("reconcile shared Services: %v", err)
				}
			}
			key := client.ObjectKey{Name: "yanet-release-netlink-dataplane-sidecar", Namespace: "yanet"}
			getNetlinkService := func() *corev1.Service {
				t.Helper()
				service := &corev1.Service{}
				if err := cl.Get(testContext, key, service); err != nil {
					t.Fatalf("declared netlink Service must exist: %v", err)
				}
				return service
			}
			reconcile()
			reconcile()
			previous := getNetlinkService()
			if err := cl.Get(testContext, client.ObjectKeyFromObject(installation), installation); err != nil {
				t.Fatalf("get installation: %v", err)
			}
			disabled := false
			installation.Spec.Components.Dataplane.Sidecars["netlink-dataplane-sidecar"] =
				yanetv1alpha1.YanetContainerOverride{Enabled: &disabled}
			if err := cl.Update(testContext, installation); err != nil {
				t.Fatalf("disable last netlink sidecar: %v", err)
			}
			reconcile()
			current := getNetlinkService()
			if current.UID != previous.UID || !reflect.DeepEqual(current.Spec, previous.Spec) {
				t.Fatal("disabling the last sidecar must not replace or change the shared Service")
			}
			component, err := helpers.ResolveBoxComponent(&config.Spec, &installation.Spec, helpers.KindDataplane, "")
			if err != nil || component == nil || len(component.Sidecars) != 1 || component.Sidecars[0].Enabled {
				t.Fatalf("Service planning must not enable workload sidecars: component=%+v err=%v", component, err)
			}
			controlplane, err := helpers.ResolveBoxComponent(&config.Spec, &installation.Spec, helpers.KindControlplane, "")
			if err != nil {
				t.Fatalf("resolve controlplane: %v", err)
			}
			buildCtx := manifests.BuildContext{Namespace: "yanet", BoxType: "release"}
			deployments, err := manifests.BuildDeployments(buildCtx, controlplane)
			if err != nil || len(deployments) != tt.wantNuma-1 {
				t.Fatalf("workload disabledNUMA override changed: deployments=%d err=%v", len(deployments), err)
			}
			for _, deployment := range deployments {
				if deployment.Labels[manifests.LabelNuma] == "1" {
					t.Fatal("per-installation disabledNUMA must still replace the cluster-wide list")
				}
			}
			services := &corev1.ServiceList{}
			if err := cl.List(testContext, services, client.MatchingLabels{manifests.LabelComponent: "controlplane"}); err != nil {
				t.Fatalf("list controlplane Services: %v", err)
			}
			if len(services.Items) != tt.wantNuma {
				t.Fatalf("disabled NUMA Services must remain unconditional: got %d, want %d", len(services.Items), tt.wantNuma)
			}
			if err := cl.Delete(testContext, current); err != nil {
				t.Fatalf("delete netlink Service: %v", err)
			}
			reconcile()
			getNetlinkService()
			if err := cl.Get(testContext, client.ObjectKeyFromObject(config), config); err != nil {
				t.Fatalf("get config: %v", err)
			}
			delete(config.Spec.BoxTypes[0].Components.Dataplane.Sidecars, "netlink-dataplane-sidecar")
			if err := cl.Update(testContext, config); err != nil {
				t.Fatalf("remove netlink wiring: %v", err)
			}
			reconcile()
			if err := cl.Get(testContext, key, &corev1.Service{}); !apierrors.IsNotFound(err) {
				t.Fatalf("removing box wiring must still prune the netlink Service: %v", err)
			}
		})
	}
}
