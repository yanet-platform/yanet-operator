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
	"slices"
	"strings"
	"testing"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/configsnapshot"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// testScheme builds a runtime.Scheme that knows the v1alpha1 API plus the
// stock apps/core kinds the reconciler creates.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := yanetv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("v1alpha1 AddToScheme: %v", err)
	}
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatalf("appsv1: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("corev1: %v", err)
	}
	return s
}

// makeReconcilerEnv wires a YanetReconciler against a fake client and
// returns it together with its initially empty snapshot store.
func makeReconcilerEnv(t *testing.T, objs ...client.Object) (*YanetReconciler, *configsnapshot.Store) {
	t.Helper()
	s := testScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		// Status subresource so reconciler.Status().Update works.
		WithStatusSubresource(&yanetv1alpha1.Yanet{}).
		Build()

	cfg := &configsnapshot.Store{}
	r := &YanetReconciler{
		Client:       cl,
		Scheme:       s,
		GlobalConfig: cfg,
	}
	return r, cfg
}

func setConfig(t *testing.T, c client.Client, spec yanetv1alpha1.YanetConfigSpec) {
	t.Helper()
	ctx := t.Context()
	cfg := &yanetv1alpha1.YanetConfig{ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName}}
	err := c.Get(ctx, client.ObjectKeyFromObject(cfg), cfg)
	cfg.Spec = spec
	switch {
	case apierrors.IsNotFound(err):
		err = c.Create(ctx, cfg)
	case err == nil:
		err = c.Update(ctx, cfg)
	}
	if err != nil {
		t.Fatalf("seed YanetConfig: %v", err)
	}
}

// minimalConfig returns a YanetConfig spec covering the smallest valid
// shape: cp+dp palette, one boxType wiring both, and one NamedPatch the
// boxType references for the controlplane.
func minimalConfig() yanetv1alpha1.YanetConfigSpec {
	return yanetv1alpha1.YanetConfigSpec{
		Components: yanetv1alpha1.ComponentsSpec{
			Controlplane: yanetv1alpha1.ControlplaneSpec{
				Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
			},
			Dataplane: yanetv1alpha1.DataplaneSpec{
				Image: yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
			},
		},
		Patches: []yanetv1alpha1.NamedPatch{
			{Name: "telegraf"}, // dry-run not used in reconciler
		},
		BoxTypes: []yanetv1alpha1.BoxType{{
			Name: "release",
			Components: yanetv1alpha1.BoxComponents{
				Controlplane: &yanetv1alpha1.BoxComponent{},
				Dataplane:    &yanetv1alpha1.BoxDataplane{},
			},
		}},
	}
}

func TestReconcileConfiguredNumaWithoutNodeMetadata(t *testing.T) {
	three := int32(3)
	for _, tt := range []struct {
		name         string
		numa         *int32
		disabled     []int32
		wantDomains  []string
		wantServices []string
	}{
		{
			name: "default", wantDomains: []string{"0"},
			wantServices: []string{"yanet-release-controlplane-numa0"},
		},
		{
			name: "configured", numa: &three, wantDomains: []string{"0", "1", "2"},
			wantServices: []string{"yanet-release-controlplane-numa0", "yanet-release-controlplane-numa1", "yanet-release-controlplane-numa2"},
		},
		{
			name: "disabled physical domains", numa: &three, disabled: []int32{0, 2}, wantDomains: []string{"1"},
			wantServices: []string{"yanet-release-controlplane-numa0", "yanet-release-controlplane-numa1", "yanet-release-controlplane-numa2"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			autoSync := true
			yanet := &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "yanet", UID: "yanet-uid", Finalizers: []string{yanetFinalizer}},
				Spec: yanetv1alpha1.YanetSpec{
					BoxType: "release", AutoSync: &autoSync,
					Components: &yanetv1alpha1.YanetComponentsOverride{
						Controlplane: &yanetv1alpha1.YanetControlplaneOverride{DisabledNuma: tt.disabled},
					},
				},
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
			r, _ := makeReconcilerEnv(t, yanet, node)
			palette := minimalConfig()
			palette.Components.Controlplane.Numa = tt.numa
			palette.Components.Controlplane.Config = &yanetv1alpha1.ConfigSource{
				HostPath: "/etc/yanet2", Args: []string{"-c", "/etc/yanet2/controlplane.d/numa{numa}.yaml"},
			}
			setConfig(t, r.Client, palette)
			testContext := context.Background()
			key := client.ObjectKeyFromObject(yanet)
			if _, err := r.Reconcile(testContext, ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			deployments := &appsv1.DeploymentList{}
			if err := r.List(testContext, deployments, client.InNamespace("yanet"), client.MatchingLabels{manifests.LabelComponent: "controlplane"}); err != nil {
				t.Fatalf("list controlplanes: %v", err)
			}
			var domains []string
			for _, deployment := range deployments.Items {
				domain := deployment.Labels[manifests.LabelNuma]
				domains = append(domains, domain)
				wantArgs := []string{"-c", "/etc/yanet2/controlplane.d/numa" + domain + ".yaml"}
				if !slices.Equal(deployment.Spec.Template.Spec.Containers[0].Args, wantArgs) {
					t.Errorf("domain %s lost its physical config path: %v", domain, deployment.Spec.Template.Spec.Containers[0].Args)
				}
			}
			slices.Sort(domains)
			if !slices.Equal(domains, tt.wantDomains) {
				t.Fatalf("rendered domains = %v, want %v", domains, tt.wantDomains)
			}
			if err := r.Get(testContext, key, yanet); err != nil {
				t.Fatalf("read status: %v", err)
			}
			if got := yanet.Status.NodesStatus[node.Name].NumaCount; int(got) != len(tt.wantDomains) {
				t.Errorf("status NUMA count = %d, want %d generated controlplanes", got, len(tt.wantDomains))
			}
			if !slices.Equal(yanet.Status.Services, tt.wantServices) {
				t.Errorf("Service roles = %v, want %v", yanet.Status.Services, tt.wantServices)
			}
		})
	}
}

func TestReconcileHugepagesFromNodeAllocatable(t *testing.T) {
	testContext := context.Background()
	installation := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "yanet", UID: "edge-uid", Finalizers: []string{yanetFinalizer}},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release", AutoSync: helpers.PtrTrue()},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{"hugepages-2Mi": resource.MustParse("16Gi")},
			Allocatable: corev1.ResourceList{"hugepages-2Mi": resource.MustParse("8Gi")},
		},
	}
	reconciler, snapshot := makeReconcilerEnv(t, installation, node)
	palette := minimalConfig()
	palette.Components.Dataplane.Hugepages = &yanetv1alpha1.Hugepages{Size: "2Mi"}
	setConfig(t, reconciler.Client, palette)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)}
	for _, wanted := range []string{"8Gi", "12Gi"} {
		node.Status.Allocatable["hugepages-2Mi"] = resource.MustParse(wanted)
		if err := reconciler.Status().Update(testContext, node); err != nil {
			t.Fatalf("update node allocatable: %v", err)
		}
		if _, err := reconciler.Reconcile(testContext, request); err != nil {
			t.Fatalf("reconcile %s allocatable: %v", wanted, err)
		}
		deployments := &appsv1.DeploymentList{}
		if err := reconciler.List(testContext, deployments, client.InNamespace("yanet"), client.MatchingLabels{manifests.LabelComponent: "dataplane"}); err != nil {
			t.Fatalf("list dataplane: %v", err)
		}
		if len(deployments.Items) != 1 {
			t.Fatalf("dataplane count = %d, want 1", len(deployments.Items))
		}
		container := deployments.Items[0].Spec.Template.Spec.Containers[0]
		want := resource.MustParse(wanted)
		for kind, resources := range map[string]corev1.ResourceList{"requests": container.Resources.Requests, "limits": container.Resources.Limits} {
			got := resources["hugepages-2Mi"]
			if got.Cmp(want) != 0 {
				t.Fatalf("%s hugepages = %s, want allocatable %s, not capacity 16Gi", kind, got.String(), wanted)
			}
		}
		if after, _ := snapshot.Get(); after.Components.Dataplane.Hugepages.Count != 0 {
			t.Fatal("reconcile published a node-specific count into shared configuration")
		}
	}
	// Losing the pool must not prevent an explicit installation shutdown.
	node.Status.Allocatable["hugepages-2Mi"] = resource.MustParse("0")
	if err := reconciler.Status().Update(testContext, node); err != nil {
		t.Fatalf("remove allocatable pool: %v", err)
	}
	if err := reconciler.Get(testContext, request.NamespacedName, installation); err != nil {
		t.Fatalf("get installation: %v", err)
	}
	installation.Spec.Enabled = helpers.PtrFalse()
	if err := reconciler.Update(testContext, installation); err != nil {
		t.Fatalf("disable installation: %v", err)
	}
	if _, err := reconciler.Reconcile(testContext, request); err != nil {
		t.Fatalf("disable without hugepages: %v", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := reconciler.List(testContext, deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list disabled workloads: %v", err)
	}
	if len(deployments.Items) != 2 {
		t.Fatalf("disabled installation must retain two zero-replica Deployments, got %d", len(deployments.Items))
	}
	for _, deployment := range deployments.Items {
		if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
			t.Fatalf("disabled workload %s still has replicas %v", deployment.Name, deployment.Spec.Replicas)
		}
	}
}

func TestReconcileMissingAutomaticHugepagesPreventsWorkloadWrites(t *testing.T) {
	installation := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "yanet", UID: "edge-uid", Finalizers: []string{yanetFinalizer}},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release", AutoSync: helpers.PtrTrue()},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	reconciler, _ := makeReconcilerEnv(t, installation, node)
	palette := minimalConfig()
	palette.Components.Dataplane.Hugepages = &yanetv1alpha1.Hugepages{Size: "2Mi"}
	palette.Components.Controlplane.Config = &yanetv1alpha1.ConfigSource{Inline: "logging: {}"}
	setConfig(t, reconciler.Client, palette)
	ctx := context.Background()
	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)})
	if err == nil || !strings.Contains(err.Error(), "no allocatable hugepages-2Mi") {
		t.Fatalf("reconcile error = %v, want missing allocatable pool", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := reconciler.List(ctx, deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	configMaps := &corev1.ConfigMapList{}
	if err := reconciler.List(ctx, configMaps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list ConfigMaps: %v", err)
	}
	if len(deployments.Items) != 0 || len(configMaps.Items) != 0 {
		t.Fatalf("failed preflight wrote resources: Deployments=%d ConfigMaps=%d", len(deployments.Items), len(configMaps.Items))
	}
}

func serviceCollisionConfig() yanetv1alpha1.YanetConfigSpec {
	cfg := minimalConfig()
	cfg.Components.Operators = []yanetv1alpha1.OperatorSpec{{
		Name: "controlplane-numa0",
		Containers: []yanetv1alpha1.OperatorContainer{{
			Name: "operator", Image: yanetv1alpha1.ImageRef{Name: "operator", Tag: "v1"},
		}},
	}}
	cfg.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{"controlplane-numa0": {}}
	return cfg
}

func TestReconcile_ServicePlanCollisionFailsBeforeApplyAndClearsReady(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		TypeMeta: metav1.TypeMeta{APIVersion: yanetv1alpha1.GroupVersion.String(), Kind: "Yanet"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "y", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType: "release", NodeSelector: map[string]string{"role": "yanet"}, AutoSync: &autoSync,
		},
		Status: yanetv1alpha1.YanetStatus{Conditions: []metav1.Condition{{
			Type: "Ready", Status: metav1.ConditionTrue, Reason: "AllChecksPassed",
		}}},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"role": "yanet"}}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, serviceCollisionConfig())

	result, err := r.reconcileYanet(context.Background(), yanet)
	if err == nil || !strings.Contains(err.Error(), "conflicting Service plans") {
		t.Fatalf("expected Service plan collision, got result=%+v err=%v", result, err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Deployments: %v", err)
	}
	if len(deployments.Items) != 0 {
		t.Fatalf("preflight collision must prevent all Deployment changes, got %d", len(deployments.Items))
	}
	services := &corev1.ServiceList{}
	if err := r.Client.List(context.Background(), services, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Services: %v", err)
	}
	if len(services.Items) != 0 {
		t.Fatalf("preflight collision must prevent both Service plans, got %d", len(services.Items))
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, got); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	conditions := make(map[string]metav1.Condition, len(got.Status.Conditions))
	for _, condition := range got.Status.Conditions {
		conditions[condition.Type] = condition
	}
	if condition := conditions["Degraded"]; condition.Status != metav1.ConditionTrue || condition.Reason != "ResourcePreflightFailed" {
		t.Errorf("unexpected Degraded condition: %+v", condition)
	}
	if condition := conditions["Ready"]; condition.Status != metav1.ConditionFalse {
		t.Errorf("Ready must be false after preflight failure: %+v", condition)
	}
}

func TestReconcile_RevalidatesComponentOverrides(t *testing.T) {
	autoSync := true
	disabled := false
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "y", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:  "release",
			AutoSync: &autoSync,
			Components: &yanetv1alpha1.YanetComponentsOverride{
				Dataplane: &yanetv1alpha1.YanetDataplaneOverride{YanetComponentOverride: yanetv1alpha1.YanetComponentOverride{
					Containers: map[string]yanetv1alpha1.YanetContainerOverride{
						yanetv1alpha1.DataplaneContainerName: {Enabled: &disabled},
					},
				}},
			},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet)
	setConfig(t, r.Client, minimalConfig())

	result, err := r.reconcileYanet(context.Background(), yanet)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("invalid persisted override result=%+v err=%v", result, err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Deployments: %v", err)
	}
	if len(deployments.Items) != 0 {
		t.Fatalf("invalid override must fail before applying Deployments: %+v", deployments.Items)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Get(
		context.Background(),
		types.NamespacedName{Name: yanet.Name, Namespace: yanet.Namespace},
		got,
	); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	for _, condition := range got.Status.Conditions {
		if condition.Type == "Degraded" && condition.Reason == "OverridesInvalid" {
			return
		}
	}
	t.Fatalf("OverridesInvalid condition not found: %+v", got.Status.Conditions)
}

func TestReconcile_InvalidPatchFailsBeforeApply(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "y", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType: "release", NodeSelector: map[string]string{"role": "yanet"}, AutoSync: &autoSync,
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"role": "yanet"}}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	palette := minimalConfig()
	palette.Patches = []yanetv1alpha1.NamedPatch{{
		Name: "invalid", Patch: runtime.RawExtension{Raw: []byte(`{"spec":{"replicas":"not-an-integer"}}`)},
	}}
	palette.BoxTypes[0].Components.Dataplane.Patches = []string{"invalid"}
	setConfig(t, r.Client, palette)

	_, err := r.reconcileYanet(context.Background(), yanet)
	if err == nil || !strings.Contains(err.Error(), "decode merged Deployment") {
		t.Fatalf("expected invalid patch preflight error, got %v", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Deployments: %v", err)
	}
	if len(deployments.Items) != 0 {
		t.Fatalf("invalid patch preflight must prevent partial rollout, got %d Deployments", len(deployments.Items))
	}
}

func TestReconcile_CrossListContainerNameCollisionFailsBeforeApply(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "y", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType: "release", NodeSelector: map[string]string{"role": "yanet"}, AutoSync: &autoSync,
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"role": "yanet"}}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	palette := minimalConfig()
	palette.Components.Dataplane.Sidecars = []yanetv1alpha1.SidecarSpec{
		{Name: "bird",
			Image: yanetv1alpha1.ImageRef{Name: "bird", Tag: "v1"},
		},
	}
	palette.BoxTypes[0].Components.Dataplane.Sidecars = map[string]yanetv1alpha1.BoxDataplaneSidecar{"bird": {}}
	setConfig(t, r.Client, palette)
	component, resolveErr := helpers.ResolveBoxComponent(&palette, &yanet.Spec, helpers.KindDataplane, "")
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	rendered, renderErr := manifests.RenderDeployments(manifests.BuildContext{YanetName: "test"}, component, nil)
	if renderErr != nil {
		t.Fatal(renderErr)
	}
	containerName := rendered[0].Spec.Template.Spec.InitContainers[0].Name
	palette.Patches = []yanetv1alpha1.NamedPatch{{
		Name: "regular-bird", Patch: runtime.RawExtension{Raw: []byte(
			`{"spec":{"template":{"spec":{"containers":[{"name":"` + containerName + `","image":"bird:v1"}]}}}}`,
		)},
	}}
	palette.BoxTypes[0].Components.Dataplane.Patches = []string{"regular-bird"}
	setConfig(t, r.Client, palette)

	_, err := r.reconcileYanet(context.Background(), yanet)
	if err == nil || !strings.Contains(err.Error(), "declare sidecars") {
		t.Fatalf("expected cross-list container name collision, got %v", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Deployments: %v", err)
	}
	if len(deployments.Items) != 0 {
		t.Fatalf("container-name preflight must prevent partial rollout, got %d Deployments", len(deployments.Items))
	}
}

func TestReconcile_StandaloneHostNetworkFailsBeforeApply(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "y", Namespace: "yanet", UID: types.UID("yanet-uid"), Finalizers: []string{yanetFinalizer},
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType: "release", NodeSelector: map[string]string{"role": "yanet"}, AutoSync: &autoSync,
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"role": "yanet"}}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	palette := minimalConfig()
	palette.Components.Operators = []yanetv1alpha1.OperatorSpec{{
		Name: "route",
		Containers: []yanetv1alpha1.OperatorContainer{{
			Name: "route", Image: yanetv1alpha1.ImageRef{Name: "route", Tag: "v1"},
		}},
	}}
	palette.Patches = []yanetv1alpha1.NamedPatch{{
		Name: "host-network", Patch: runtime.RawExtension{Raw: []byte(`{"spec":{"template":{"spec":{"hostNetwork":true}}}}`)},
	}}
	palette.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{
		"route": {Patches: []string{"host-network"}},
	}
	setConfig(t, r.Client, palette)

	_, err := r.reconcileYanet(context.Background(), yanet)
	if err == nil || !strings.Contains(err.Error(), "hostNetwork is unsupported") {
		t.Fatalf("expected private-network rejection, got %v", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list Deployments: %v", err)
	}
	if len(deployments.Items) != 0 {
		t.Fatalf("host-port preflight must prevent partial rollout, got %d Deployments", len(deployments.Items))
	}
}

// TestReconcile_Disabled_ScalesToZero verifies that spec.enabled=false
// is a "scale-to-zero" switch, not a reconcile pause: Deployments and
// Services are still rendered (so the user can inspect generated specs
// and patches still take effect) but every Deployment must have
// replicas=0 regardless of per-component overrides.
//
// To freeze the operator's view of the CR entirely, the user is
// expected to set spec.autoSync=false instead — that path is covered by
// TestReconcile_AutoSyncOff_OutOfSync.
func TestReconcile_Disabled_ScalesToZero(t *testing.T) {
	false_ := false
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			Enabled:      &false_,
			AutoSync:     &autoSync,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"role": "yanet"},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())

	// First reconcile installs the finalizer.
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Errorf("disabled reconcile must not error: %v", err)
	}

	deps := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deps: %v", err)
	}
	if len(deps.Items) < 2 {
		t.Fatalf("expected >=2 deployments (cp+dp) even when disabled, got %d", len(deps.Items))
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
			t.Errorf("deployment %q: spec.enabled=false must force replicas=0, got %v",
				d.Name, d.Spec.Replicas)
		}
	}
}

func TestReconcile_NoSnapshot_Requeues(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
	}
	r, _ := makeReconcilerEnv(t, yanet) // empty snapshot
	// First reconcile installs the finalizer.
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	// Re-fetch to pick up the finalizer added by the first call,
	// then exercise the snapshot branch.
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	res, err := r.reconcileYanet(context.Background(), yanet)
	if err != nil {
		t.Errorf("missing snapshot must not error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("missing snapshot must requeue: %+v", res)
	}
}

func TestReconcile_GlobalStop(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
	}
	r, _ := makeReconcilerEnv(t, yanet)
	palette := minimalConfig()
	palette.Stop = true
	setConfig(t, r.Client, palette)
	res, err := r.reconcileYanet(context.Background(), yanet)
	if err != nil || res != (ctrl.Result{}) {
		t.Errorf("global stop must short-circuit: %+v %v", res, err)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(yanet), got); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	if controllerutil.ContainsFinalizer(got, yanetFinalizer) {
		t.Fatal("global stop must not install a finalizer")
	}
}

func TestReconcile_GlobalStopLoadedFromAPIBeforeSnapshot(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
	}
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	config.Spec.Stop = true
	r, _ := makeReconcilerEnv(t, yanet, config)

	res, err := r.reconcileYanet(context.Background(), yanet)
	if err != nil || res != (ctrl.Result{}) {
		t.Fatalf("persisted global stop must short-circuit before snapshot startup: %+v %v", res, err)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(yanet), got); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	if controllerutil.ContainsFinalizer(got, yanetFinalizer) {
		t.Fatal("persisted global stop must prevent finalizer installation before snapshot startup")
	}
}

func TestReconcile_NoMatchingNodes_StatusEmpty(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet)
	setConfig(t, r.Client, minimalConfig())
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("err: %v", err)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, got); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if len(got.Status.NodesStatus) != 0 {
		t.Errorf("no nodes ⇒ NodesStatus empty, got %v", got.Status.NodesStatus)
	}
}

func TestReconcile_AutoSyncOff_OutOfSync(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			// AutoSync nil ⇒ defaults to false
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"role": "yanet"},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())

	// First reconcile installs the finalizer; second one runs
	// the actual reconciliation against the populated snapshot.
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("err: %v", err)
	}
	got := &yanetv1alpha1.Yanet{}
	_ = r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, got)

	// AutoSync off ⇒ no Deployment created on the cluster
	deps := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deps: %v", err)
	}
	if len(deps.Items) != 0 {
		t.Errorf("AutoSync=false: expected 0 deployments, got %d", len(deps.Items))
	}
	// Status should track the would-be deployments under OutOfSync.
	if len(got.Status.NodesStatus["node-1"].Deployments) == 0 {
		t.Errorf("expected node status to enumerate deployments: %+v", got.Status.NodesStatus)
	}
}

func TestReconcile_AutoSyncOn_CreatesDeploymentsAndReportsSharedServices(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"role": "yanet"},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())

	// First reconcile installs the finalizer.
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("err: %v", err)
	}
	deps := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deps: %v", err)
	}
	if len(deps.Items) < 2 {
		t.Errorf("expected >=2 deployments (cp+dp), got %d: %+v", len(deps.Items), deps.Items)
	}
	svcs := &corev1.ServiceList{}
	if err := r.Client.List(context.Background(), svcs, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list svcs: %v", err)
	}
	if len(svcs.Items) != 0 {
		t.Errorf("Yanet reconciler must not own shared Services, got %d", len(svcs.Items))
	}

	got := &yanetv1alpha1.Yanet{}
	_ = r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, got)
	if len(got.Status.Sync.Synced) == 0 {
		t.Errorf("Status.Sync.Synced should not be empty: %+v", got.Status.Sync)
	}
	if len(got.Status.Services) == 0 {
		t.Errorf("Status.Services should list created services: %+v", got.Status.Services)
	}
}

func TestReconcile_CordonedNodeRemainsSelected(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{"role": "yanet"}},
		Spec:       corev1.NodeSpec{Unschedulable: true},
	}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatalf("err: %v", err)
	}
	deps := &appsv1.DeploymentList{}
	if err := r.Client.List(context.Background(), deps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deployments: %v", err)
	}
	if len(deps.Items) != 2 {
		t.Fatalf("cordoned node must retain desired cp+dp, got %d deployments", len(deps.Items))
	}
	if err := r.Client.Get(context.Background(), request.NamespacedName, yanet); err != nil {
		t.Fatalf("get Yanet: %v", err)
	}
	if len(yanet.Status.NodesStatus[node.Name].Deployments) != 2 {
		t.Errorf("cordoned node must remain in desired status: %+v", yanet.Status.NodesStatus)
	}
}

func TestAggregateSyncStatus(t *testing.T) {
	in := map[string]yanetv1alpha1.NodeStatus{
		"a": {Deployments: map[string]string{"d1": "synced", "d2": "error"}},
		"b": {Deployments: map[string]string{"d3": "sync-waiting", "d4": "out-of-sync (missing)"}},
	}
	out := aggregateSyncStatus(in)
	if len(out.Synced) != 1 || out.Synced[0] != "d1" {
		t.Errorf("synced bucket: %+v", out.Synced)
	}
	if len(out.Error) != 1 || out.Error[0] != "d2" {
		t.Errorf("error bucket: %+v", out.Error)
	}
	if len(out.SyncWaiting) != 1 || out.SyncWaiting[0] != "d3" {
		t.Errorf("syncwaiting bucket: %+v", out.SyncWaiting)
	}
	if len(out.OutOfSync) != 1 || out.OutOfSync[0] != "d4" {
		t.Errorf("outofsync bucket: %+v", out.OutOfSync)
	}
}

// TestReconcile_AutoSyncOff_PreservesHandEditsOnExistingResources
// proves that with spec.autoSync=false the reconciler MUST NOT touch
// any Deployment or ConfigMap it had previously created from
// this Yanet CR. The user is expected to be able to manually mutate
// them (and even delete some of them via orphan-prune skip) without
// the operator fighting back.
//
// Coverage matrix (autoSync=false):
//   - Deployment.Spec hand-edit          → not reverted   (line A)
//   - ConfigMap.Data hand-edit           → not reverted   (line B)
//   - Orphan Deployment left in place    → not deleted    (line C, also covered by TestPruneOrphans_AutoSyncFalse_DoesNotDelete)
func TestReconcile_AutoSyncOff_PreservesHandEditsOnExistingResources(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"role": "yanet"},
		},
	}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())
	testContext := context.Background()

	// Phase 1: autoSync=true creates the resources from scratch.
	if _, err := r.reconcileYanet(testContext, yanet); err != nil {
		t.Fatalf("phase1 finalizer install: %v", err)
	}
	if err := r.Client.Get(testContext, types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("phase1 re-get: %v", err)
	}
	if _, err := r.reconcileYanet(testContext, yanet); err != nil {
		t.Fatalf("phase1 reconcile: %v", err)
	}

	deps := &appsv1.DeploymentList{}
	if err := r.Client.List(testContext, deps, client.InNamespace("yanet")); err != nil {
		t.Fatalf("list deps: %v", err)
	}
	if len(deps.Items) == 0 {
		t.Fatalf("phase1: expected deployments to be created")
	}
	// Hand-edit a Deployment (line A): bump replicas to a value the
	// operator would never generate (99) and add a foreign label.
	targetDep := &deps.Items[0]
	handEditedReplicas := int32(99)
	targetDep.Spec.Replicas = &handEditedReplicas
	if targetDep.Labels == nil {
		targetDep.Labels = map[string]string{}
	}
	targetDep.Labels["operator.example.com/owned-by-human"] = "yes"
	if err := r.Client.Update(testContext, targetDep); err != nil {
		t.Fatalf("hand-edit deployment: %v", err)
	}
	depKey := types.NamespacedName{Name: targetDep.Name, Namespace: targetDep.Namespace}

	// Hand-create a "previous-generation" ConfigMap that looks like
	// it once belonged to the CR (carries the LabelYanet label so
	// pruneOrphans considers it for deletion) and verify autoSync=false
	// neither rewrites nor removes it (line C/D).
	staleCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-cm-from-previous-generation",
			Namespace: "yanet",
			Labels: map[string]string{
				"yanet.yanet-platform.io/yanet": yanet.Name,
			},
		},
		Data: map[string]string{"config": "human-managed content"},
	}
	if err := r.Client.Create(testContext, staleCM); err != nil {
		t.Fatalf("seed stale CM: %v", err)
	}
	cmKey := types.NamespacedName{Name: staleCM.Name, Namespace: staleCM.Namespace}

	// Phase 2: flip autoSync to false. The reconciler must observe
	// drift but must NOT push the hand edits back.
	if err := r.Client.Get(testContext, types.NamespacedName{Name: "y", Namespace: "yanet"}, yanet); err != nil {
		t.Fatalf("phase2 re-get yanet: %v", err)
	}
	off := false
	yanet.Spec.AutoSync = &off
	if err := r.Client.Update(testContext, yanet); err != nil {
		t.Fatalf("phase2 disable autoSync: %v", err)
	}
	if _, err := r.reconcileYanet(testContext, yanet); err != nil {
		t.Fatalf("phase2 reconcile: %v", err)
	}

	// Assert line A: hand-edited Deployment is untouched.
	gotDep := &appsv1.Deployment{}
	if err := r.Client.Get(testContext, depKey, gotDep); err != nil {
		t.Fatalf("re-get deployment: %v", err)
	}
	if gotDep.Spec.Replicas == nil || *gotDep.Spec.Replicas != handEditedReplicas {
		t.Errorf("autoSync=false MUST preserve hand-edited replicas, got %v (want %d)",
			gotDep.Spec.Replicas, handEditedReplicas)
	}
	if gotDep.Labels["operator.example.com/owned-by-human"] != "yes" {
		t.Errorf("autoSync=false MUST preserve foreign labels on Deployment, got %v", gotDep.Labels)
	}

	// Assert line B/C: pre-existing CM is left alone (content
	// preserved AND object not garbage-collected by prune).
	gotCM := &corev1.ConfigMap{}
	if err := r.Client.Get(testContext, cmKey, gotCM); err != nil {
		t.Fatalf("autoSync=false MUST NOT delete pre-existing CM, got err=%v", err)
	}
	if gotCM.Data["config"] != "human-managed content" {
		t.Errorf("autoSync=false MUST preserve CM content, got %q", gotCM.Data["config"])
	}
}
