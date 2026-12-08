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
	"testing"
	"time"

	"github.com/go-logr/logr"
	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// silentLogger returns a no-op logr.Logger suitable for unit tests
// that do not care about log output.
func silentLogger() logr.Logger {
	return logr.Discard()
}

// reconcileTwice performs the finalizer-install step and then the
// real reconcile, returning the second call's (Result, error). It
// also re-fetches the Yanet so callers always see the latest copy.
func reconcileTwice(t *testing.T, r *YanetReconciler, yanet *yanetv1alpha1.Yanet) {
	t.Helper()
	testContext := context.Background()
	if _, err := r.reconcileYanet(testContext, yanet); err != nil {
		t.Fatalf("finalizer install: %v", err)
	}
	if err := r.Client.Get(testContext, types.NamespacedName{Name: yanet.Name, Namespace: yanet.Namespace}, yanet); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	if _, err := r.reconcileYanet(testContext, yanet); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// ---------------------------------------------------------------------------
// H1: finalizer
// ---------------------------------------------------------------------------

func TestReconcile_FirstReconcile_AddsFinalizer(t *testing.T) {
	testContext := context.Background()
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet", UID: "owner"},
		Spec:       yanetv1alpha1.YanetSpec{BoxType: "release", AutoSync: &autoSync},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	setConfig(t, r.Client, minimalConfig())

	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}
	result, reconcileErr := r.Reconcile(testContext, request)
	if reconcileErr != nil {
		t.Fatalf("reconcile: %v", reconcileErr)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > time.Second {
		t.Errorf("finalizer installation must explicitly schedule a prompt follow-up: %+v", result)
	}
	got := &yanetv1alpha1.Yanet{}
	if err := r.Client.Get(testContext, request.NamespacedName, got); err != nil {
		t.Fatalf("re-get: %v", err)
	}
	found := false
	for _, f := range got.ObjectMeta.Finalizers {
		if f == yanetFinalizer {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("finalizer %q must be added on first reconcile, got %v", yanetFinalizer, got.ObjectMeta.Finalizers)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(testContext, deployments, client.InNamespace(yanet.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(deployments.Items) != 0 {
		t.Fatal("workloads must wait for the finalizer follow-up")
	}
	// Drive the scheduled pass without wall-clock sleeps or a fake manager.
	result, reconcileErr = r.Reconcile(testContext, request)
	if reconcileErr != nil || result.RequeueAfter != 0 {
		t.Fatalf("follow-up must converge: result=%+v err=%v", result, reconcileErr)
	}
	if err := r.List(testContext, deployments, client.InNamespace(yanet.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(deployments.Items) != 2 {
		t.Fatalf("follow-up must create controlplane and dataplane, got %d workloads", len(deployments.Items))
	}
	for _, deployment := range deployments.Items {
		owner := metav1.GetControllerOf(&deployment)
		if owner == nil || owner.UID != yanet.UID {
			t.Errorf("workload %s lacks installation ownership: %+v", deployment.Name, owner)
		}
	}
	if err := r.Get(testContext, request.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Sync.Synced) != 2 {
		t.Fatalf("follow-up must report both workloads synced: %+v", got.Status.Sync)
	}
}

func TestReconcile_DeletionTimestamp_RunsCleanupAndRemovesFinalizer(t *testing.T) {
	autoSync := true
	now := metav1.Now()
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "y",
			Namespace:         "yanet",
			Finalizers:        []string{yanetFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
		},
	}
	// Pre-existing Deployment/Service/ConfigMap labelled as ours. The Service is
	// owned by YanetConfig and is outside Yanet finalizer cleanup.
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "y-cp-old",
			Namespace: "yanet",
			Labels:    map[string]string{manifests.LabelYanet: "y"},
		},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "y-svc-old",
			Namespace: "yanet",
			Labels:    map[string]string{manifests.LabelYanet: "y"},
		},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "y-cm-old",
			Namespace: "yanet",
			Labels:    map[string]string{manifests.LabelYanet: "y"},
		},
	}
	dep.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	cm.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	r, _ := makeReconcilerEnv(t, yanet, dep, svc, cm)

	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("delete reconcile: %v", err)
	}
	// All Yanet-managed resources are gone.
	gotDep := &appsv1.Deployment{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y-cp-old", Namespace: "yanet"}, gotDep); !apierrors.IsNotFound(err) {
		t.Errorf("expected Deployment deleted, got err=%v", err)
	}
	gotSvc := &corev1.Service{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y-svc-old", Namespace: "yanet"}, gotSvc); err != nil {
		t.Errorf("Service must be left for YanetConfig reconciliation, got err=%v", err)
	}
	gotCM := &corev1.ConfigMap{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y-cm-old", Namespace: "yanet"}, gotCM); !apierrors.IsNotFound(err) {
		t.Errorf("expected ConfigMap deleted, got err=%v", err)
	}
	// Finalizer was removed (the fake client then GCs the CR).
	got := &yanetv1alpha1.Yanet{}
	err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y", Namespace: "yanet"}, got)
	if err == nil {
		for _, f := range got.ObjectMeta.Finalizers {
			if f == yanetFinalizer {
				t.Errorf("finalizer must have been removed, got %v", got.ObjectMeta.Finalizers)
			}
		}
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("re-get: %v", err)
	}
}

// ---------------------------------------------------------------------------
// H2: prune orphans
// ---------------------------------------------------------------------------

func TestPruneOrphans_DeletesUnknownDeployments(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
	}
	keep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "keep", Namespace: "yanet",
			Labels: map[string]string{manifests.LabelYanet: "y"},
		},
	}
	drop := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "drop", Namespace: "yanet",
			Labels: map[string]string{manifests.LabelYanet: "y"},
		},
	}
	other := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: "yanet",
			Labels: map[string]string{manifests.LabelYanet: "another-yanet"},
		},
	}
	keep.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	drop.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	r, _ := makeReconcilerEnv(t, yanet, keep, drop, other)

	desired := newDesiredSet()
	desired.Deployments["keep"] = struct{}{}
	count, err := r.pruneOrphans(context.Background(), yanet, desired, true, silentLogger())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if count.Deleted != 1 {
		t.Errorf("expected 1 orphan deleted, got %d", count.Deleted)
	}
	// keep present
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "keep", Namespace: "yanet"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("kept Deployment must remain: %v", err)
	}
	// drop gone
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "drop", Namespace: "yanet"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("orphan must be deleted, got err=%v", err)
	}
	// other untouched
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "other", Namespace: "yanet"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("foreign Deployment must not be touched: %v", err)
	}
}

// TestPruneOrphans_DeletesStaleInlineConfigMap simulates an inline
// patch whose content changed between reconciles: the old hash-named
// ConfigMap is no longer in the desired set but still carries the
// LabelYanet label, so prune must delete it while keeping the
// freshly-named one.
func TestPruneOrphans_DeletesStaleInlineConfigMap(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
	}
	stale := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cp-cfg-deadbeef", Namespace: "yanet",
			Labels: map[string]string{
				manifests.LabelYanet:     "y",
				manifests.LabelComponent: "controlplane",
			},
		},
		Data: map[string]string{"config": "old content"},
	}
	fresh := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cp-cfg-cafef00d", Namespace: "yanet",
			Labels: map[string]string{
				manifests.LabelYanet:     "y",
				manifests.LabelComponent: "controlplane",
			},
		},
		Data: map[string]string{"config": "new content"},
	}
	foreign := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-cfg", Namespace: "yanet",
			Labels: map[string]string{manifests.LabelYanet: "another-yanet"},
		},
	}
	stale.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	fresh.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	r, _ := makeReconcilerEnv(t, yanet, stale, fresh, foreign)

	desired := newDesiredSet()
	desired.ConfigMaps[fresh.Name] = struct{}{}

	count, err := r.pruneOrphans(context.Background(), yanet, desired, true, silentLogger())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if count.Deleted != 1 {
		t.Errorf("expected exactly 1 orphan deleted, got %d", count.Deleted)
	}

	// Stale CM (old hash) must be gone.
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: stale.Name, Namespace: "yanet"}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("stale inline ConfigMap must be deleted, got err=%v", err)
	}
	// Fresh CM (new hash) must remain.
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: fresh.Name, Namespace: "yanet"}, &corev1.ConfigMap{}); err != nil {
		t.Errorf("fresh inline ConfigMap must remain: %v", err)
	}
	// Foreign Yanet's CM must not be touched.
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: foreign.Name, Namespace: "yanet"}, &corev1.ConfigMap{}); err != nil {
		t.Errorf("foreign ConfigMap must not be touched: %v", err)
	}
}

func TestPruneOrphans_AutoSyncFalse_DoesNotDelete(t *testing.T) {
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
	}
	drop := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "drop", Namespace: "yanet",
			Labels: map[string]string{manifests.LabelYanet: "y"},
		},
	}
	drop.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	r, _ := makeReconcilerEnv(t, yanet, drop)

	count, err := r.pruneOrphans(context.Background(), yanet, newDesiredSet(), false, silentLogger())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if count.Deleted != 0 || len(count.RetainedDeployments) != 1 {
		t.Errorf("expected 1 retained orphan and no deletions, got %+v", count)
	}
	// not actually deleted
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "drop", Namespace: "yanet"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("autoSync=false ⇒ orphan must remain, got err=%v", err)
	}
}

// ---------------------------------------------------------------------------
// H3: UpdateWindow throttle for the path
// ---------------------------------------------------------------------------

func yanetOwnerReferenceForTest() metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: "yanet.yanet-platform.io/v1alpha1",
		Kind:       "Yanet",
		Name:       "y",
		UID:        "owner",
		Controller: &controller,
	}
}

func TestApplyDeployment_UpdateWindowThrottlesCrossHostUpdate(t *testing.T) {
	// Pre-create a Deployment on node-A so the second call sees a
	// drift to apply; record a recent update on node-A so node-B
	// gets throttled.
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "cp",
			Namespace:       "yanet",
			Labels:          map[string]string{"v": "new"},
			OwnerReferences: []metav1.OwnerReference{yanetOwnerReferenceForTest()},
		},
	}
	existing := desired.DeepCopy()
	existing.Labels = map[string]string{"v": "old"}
	r, _ := makeReconcilerEnv(t, existing)

	// Simulate "node-A just updated 10 ms ago".
	r.lock.Lock()
	r.lastUpdateTS = time.Now()
	r.lastUpdateHost = "node-A"
	r.lock.Unlock()

	state, requeue, err := r.applyDeployment(
		context.Background(),
		desired.DeepCopy(),
		true,           // autoSync
		1*time.Hour,    // updateWindow far in the future
		"node-B",       // different host triggers throttle
		silentLogger(), // logger
	)
	if err != nil {
		t.Fatalf("applyDeployment: %v", err)
	}
	if state != "sync-waiting" {
		t.Errorf("expected sync-waiting on cross-host throttle, got %q", state)
	}
	if requeue == 0 {
		t.Errorf("expected non-zero requeue on throttle, got %v", requeue)
	}
	// Existing Deployment must NOT have been updated.
	got := &appsv1.Deployment{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "cp", Namespace: "yanet"}, got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Labels["v"] != "old" {
		t.Errorf("Deployment must not have been updated, got labels=%v", got.Labels)
	}
}

func TestApplyDeployment_UpdateWindowZero_AlwaysApplies(t *testing.T) {
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "cp",
			Namespace:       "yanet",
			OwnerReferences: []metav1.OwnerReference{yanetOwnerReferenceForTest()},
		},
	}
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "cp",
			Namespace:       "yanet",
			Labels:          map[string]string{"v": "new"},
			OwnerReferences: []metav1.OwnerReference{yanetOwnerReferenceForTest()},
		},
	}
	r, _ := makeReconcilerEnv(t, existing)

	state, requeue, err := r.applyDeployment(
		context.Background(),
		desired.DeepCopy(),
		true, // autoSync
		0,    // updateWindow=0 disables throttle
		"node-B",
		silentLogger(),
	)
	if err != nil {
		t.Fatalf("applyDeployment: %v", err)
	}
	if state != "synced" {
		t.Errorf("expected synced when updateWindow=0, got %q (requeue=%v)", state, requeue)
	}
}

func TestApplyDeployment_RejectsForeignOwner(t *testing.T) {
	existingOwner := yanetOwnerReferenceForTest()
	existingOwner.Name = "other"
	existing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:            "cp",
		Namespace:       "yanet",
		OwnerReferences: []metav1.OwnerReference{existingOwner},
	}}
	desired := existing.DeepCopy()
	desired.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	desired.Labels = map[string]string{"v": "new"}
	r, _ := makeReconcilerEnv(t, existing)

	state, _, err := r.applyDeployment(
		context.Background(), desired, true, 0, "node-B", silentLogger(),
	)
	if err == nil || state != "error" {
		t.Fatalf("foreign Deployment owner must be rejected, state=%q err=%v", state, err)
	}
}

// ---------------------------------------------------------------------------
// H5: conditions
// ---------------------------------------------------------------------------

func TestComputeConditions_Healthy(t *testing.T) {
	y := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet", Generation: 7},
		Status: yanetv1alpha1.YanetStatus{
			Sync: yanetv1alpha1.SyncStatus{Synced: []string{"d1", "d2"}},
		},
	}
	got := computeConditions(y, nil)
	statusByType := map[string]metav1.ConditionStatus{}
	for _, c := range got {
		statusByType[c.Type] = c.Status
	}
	if statusByType["Available"] != metav1.ConditionTrue {
		t.Errorf("Available=True expected, got %v", statusByType["Available"])
	}
	if statusByType["Progressing"] != metav1.ConditionFalse {
		t.Errorf("Progressing=False expected, got %v", statusByType["Progressing"])
	}
	if statusByType["Degraded"] != metav1.ConditionFalse {
		t.Errorf("Degraded=False expected, got %v", statusByType["Degraded"])
	}
	if statusByType["Ready"] != metav1.ConditionTrue {
		t.Errorf("Ready=True expected, got %v", statusByType["Ready"])
	}
}

func TestComputeConditions_OperatorMissing_Degraded(t *testing.T) {
	y := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
	}
	got := computeConditions(y, map[string]struct{}{"telegraf": {}})
	for _, c := range got {
		if c.Type == "Degraded" {
			if c.Status != metav1.ConditionTrue {
				t.Errorf("Degraded must be True, got %v", c.Status)
			}
			if c.Reason != "OperatorMissing" {
				t.Errorf("Degraded reason: got %q want %q", c.Reason, "OperatorMissing")
			}
			return
		}
	}
	t.Errorf("Degraded condition missing")
}

func TestComputeConditions_SyncWaiting_ProgressingTrue(t *testing.T) {
	y := &yanetv1alpha1.Yanet{
		Status: yanetv1alpha1.YanetStatus{
			Sync: yanetv1alpha1.SyncStatus{SyncWaiting: []string{"cp"}},
		},
	}
	got := computeConditions(y, nil)
	for _, c := range got {
		if c.Type == "Progressing" {
			if c.Status != metav1.ConditionTrue {
				t.Errorf("Progressing must be True with SyncWaiting, got %v", c.Status)
			}
			if c.Reason != "WaitingForUpdateWindow" {
				t.Errorf("Progressing reason: got %q want WaitingForUpdateWindow", c.Reason)
			}
			return
		}
	}
	t.Errorf("Progressing condition missing")
}

func TestComputeConditions_PreservesLastTransitionTime(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	y := &yanetv1alpha1.Yanet{
		Status: yanetv1alpha1.YanetStatus{
			Conditions: []metav1.Condition{{
				Type:               "Available",
				Status:             metav1.ConditionTrue,
				Reason:             "AllSynced",
				LastTransitionTime: old,
			}},
		},
	}
	got := computeConditions(y, nil)
	for _, c := range got {
		if c.Type == "Available" {
			if !c.LastTransitionTime.Equal(&old) {
				t.Errorf("LastTransitionTime must be preserved when Status/Reason unchanged: got %v want %v", c.LastTransitionTime, old)
			}
			return
		}
	}
}

func TestSetConditionsDegraded_ClearsReady(t *testing.T) {
	y := &yanetv1alpha1.Yanet{}
	setConditionsDegraded(y, "ConfigNotLoaded", "snap empty")
	if len(y.Status.Conditions) != 2 {
		t.Fatalf("expected Degraded and Ready conditions, got %d", len(y.Status.Conditions))
	}
	conditions := make(map[string]metav1.Condition, len(y.Status.Conditions))
	for _, condition := range y.Status.Conditions {
		conditions[condition.Type] = condition
	}
	if condition := conditions["Degraded"]; condition.Status != metav1.ConditionTrue || condition.Reason != "ConfigNotLoaded" {
		t.Errorf("unexpected Degraded condition: %+v", condition)
	}
	if condition := conditions["Ready"]; condition.Status != metav1.ConditionFalse {
		t.Errorf("Ready must be false on an early reconcile error: %+v", condition)
	}
}

// ---------------------------------------------------------------------------
// H5: pod aggregation
// ---------------------------------------------------------------------------

func TestReconcile_ReportsRunningDataplaneTags(t *testing.T) {
	yanet := reviewYanet()
	pod := func(name, component, image string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "yanet",
				Labels: map[string]string{manifests.LabelYanet: "y", manifests.LabelComponent: component},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: component, Image: image},
				{Name: "exporter", Image: "registry.example:5000/exporter:9.9"},
			}},
			Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{
				{Name: component, Image: image, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "exporter", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}},
		}
	}
	foreign := pod("p-foreign", "dataplane", "registry.example/dp:foreign", corev1.PodRunning)
	foreign.Labels[manifests.LabelYanet] = "another-yanet"
	old := pod("p-old", "dataplane", "registry.example:5000/yanet/dp:0.8.0@sha256:0123", corev1.PodRunning)
	r, _ := makeReconcilerEnv(t,
		yanet, foreign, old,
		pod("p-new", "dataplane", "registry.example:5000/yanet/dp:0.8.1", corev1.PodRunning),
		pod("p-pending", "dataplane", "registry.example/dp:0.9.0", corev1.PodPending),
		pod("p-controlplane", "controlplane", "registry.example/cp:0.7.0", corev1.PodRunning),
	)
	setConfig(t, r.Client, minimalConfig())
	checkStatus := func(wantVersion string) {
		t.Helper()
		if _, err := reviewReconcile(t.Context(), r, yanet); err != nil {
			t.Fatal(err)
		}
		current := &yanetv1alpha1.Yanet{}
		if err := r.Get(t.Context(), client.ObjectKeyFromObject(yanet), current); err != nil {
			t.Fatal(err)
		}
		if got, want := current.Status.Pods[corev1.PodRunning], []string{"p-controlplane", "p-new", "p-old"}; !slices.Equal(got, want) {
			t.Errorf("Running bucket: got %v want %v", got, want)
		}
		if got := current.Status.Pods[corev1.PodPending]; !slices.Equal(got, []string{"p-pending"}) {
			t.Errorf("Pending bucket: got %v want [p-pending]", got)
		}
		if got := current.Status.Version; got != wantVersion {
			t.Errorf("version: got %q want %q", got, wantVersion)
		}
	}
	checkStatus("0.8.0,0.8.1")

	// The exporter keeps running, so the Pod phase is unchanged even though
	// the dataplane container is now waiting to restart.
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(old), old); err != nil {
		t.Fatal(err)
	}
	old.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	if err := r.Status().Update(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	checkStatus("0.8.1")
}

// ---------------------------------------------------------------------------
// H1+H2 end-to-end via reconcile
// ---------------------------------------------------------------------------

func TestReconcile_AutoSyncOn_PrunesOrphanDeployment(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
			Components: &yanetv1alpha1.YanetComponentsOverride{
				Operators: map[string]yanetv1alpha1.YanetComponentOverride{"removed": {}},
			},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"role": "yanet"},
		},
	}
	// Pre-existing orphan Deployment that would not be regenerated.
	orphan := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "y-old-component",
			Namespace: "yanet",
			Labels:    map[string]string{manifests.LabelYanet: "y"},
		},
	}
	orphan.OwnerReferences = []metav1.OwnerReference{yanetOwnerReferenceForTest()}
	r, _ := makeReconcilerEnv(t, yanet, node, orphan)
	setConfig(t, r.Client, minimalConfig())

	reconcileTwice(t, r, yanet)

	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: "y-old-component", Namespace: "yanet"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("expected orphan Deployment deleted, got err=%v", err)
	}
}

func TestReconcile_RemovesSidecarDespiteStaleOverride(t *testing.T) {
	autoSync := true
	yanet := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "y", Namespace: "yanet"},
		Spec: yanetv1alpha1.YanetSpec{
			BoxType:      "release",
			NodeSelector: map[string]string{"role": "yanet"},
			AutoSync:     &autoSync,
			Components: &yanetv1alpha1.YanetComponentsOverride{
				Dataplane: &yanetv1alpha1.YanetDataplaneOverride{
					Sidecars: map[string]yanetv1alpha1.YanetContainerOverride{
						"bird": {Tag: "override"},
					},
				},
			},
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-1", Labels: map[string]string{"role": "yanet"},
	}}
	r, _ := makeReconcilerEnv(t, yanet, node)
	config := minimalConfig()
	config.Components.Dataplane.Sidecars = []yanetv1alpha1.SidecarSpec{
		{Name: "bird",
			Image: yanetv1alpha1.ImageRef{Name: "bird", Tag: "v1"},
		},
	}
	config.BoxTypes[0].Components.Dataplane.Sidecars = map[string]yanetv1alpha1.BoxDataplaneSidecar{
		"bird": {},
	}
	setConfig(t, r.Client, config)
	reconcileTwice(t, r, yanet)

	getDataplane := func() *appsv1.Deployment {
		deployments := &appsv1.DeploymentList{}
		if err := r.List(context.Background(), deployments, client.InNamespace("yanet")); err != nil {
			t.Fatalf("list Deployments: %v", err)
		}
		for i := range deployments.Items {
			deployment := &deployments.Items[i]
			if deployment.Labels[manifests.LabelComponent] == string(helpers.KindDataplane) {
				return deployment
			}
		}
		t.Fatal("dataplane Deployment not found")
		return nil
	}
	hasBird := func(deployment *appsv1.Deployment) bool {
		for i := range deployment.Spec.Template.Spec.InitContainers {
			if deployment.Spec.Template.Spec.InitContainers[i].Image == "bird:override" {
				return true
			}
		}
		return false
	}
	if !hasBird(getDataplane()) {
		t.Fatal("initial dataplane Deployment is missing BIRD sidecar")
	}

	setConfig(t, r.Client, minimalConfig())
	if _, err := r.reconcileYanet(context.Background(), yanet); err != nil {
		t.Fatalf("reconcile sidecar removal: %v", err)
	}
	if hasBird(getDataplane()) {
		t.Fatal("stale override kept removed BIRD sidecar running")
	}
}
