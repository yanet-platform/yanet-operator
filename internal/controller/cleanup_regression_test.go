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
	"errors"
	"testing"
	"time"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileDeletionIgnoresLabelDrift(t *testing.T) {
	for _, label := range []string{"", "another-installation"} {
		t.Run("label="+label, func(t *testing.T) {
			testContext := context.Background()
			yanet := &yanetv1alpha1.Yanet{ObjectMeta: metav1.ObjectMeta{
				Name: "y", Namespace: "yanet", UID: "current-owner", Finalizers: []string{yanetFinalizer},
			}}
			owner := *metav1.NewControllerRef(yanet, yanetv1alpha1.GroupVersion.WithKind("Yanet"))
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: "owned", Namespace: yanet.Namespace, UID: "deployment-uid",
				OwnerReferences: []metav1.OwnerReference{owner}, Finalizers: []string{"test.example/hold"},
			}}
			if label != "" {
				deployment.Labels = map[string]string{manifests.LabelYanet: label}
			}
			foreign := deployment.DeepCopy()
			foreign.Name, foreign.UID = "foreign", "foreign-uid"
			foreign.OwnerReferences[0].UID = "previous-owner"
			foreign.Labels = map[string]string{manifests.LabelYanet: yanet.Name}
			r, _ := makeReconcilerEnv(t, yanet, deployment, foreign)
			if err := r.Delete(testContext, yanet); err != nil {
				t.Fatal(err)
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}
			result, err := r.Reconcile(testContext, request)
			if err != nil || result.RequeueAfter == 0 {
				t.Fatalf("waiting for dependent deletion: result=%+v err=%v", result, err)
			}
			if err := r.Get(testContext, client.ObjectKeyFromObject(deployment), deployment); err != nil {
				t.Fatal(err)
			}
			if deployment.DeletionTimestamp.IsZero() {
				t.Fatal("owned Deployment with label drift must begin deletion")
			}
			if err := r.Get(testContext, request.NamespacedName, yanet); err != nil || len(yanet.Finalizers) == 0 {
				t.Fatalf("owner must retain finalizer while dependent exists: %v", err)
			}
			// The fake client has no garbage collector. Release the dependent only
			// after asserting the public reconcile initiated deletion and waited.
			deployment.Finalizers = nil
			if err := r.Update(testContext, deployment); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(testContext, request); err != nil {
				t.Fatal(err)
			}
			if err := r.Get(testContext, request.NamespacedName, &yanetv1alpha1.Yanet{}); !apierrors.IsNotFound(err) {
				t.Fatalf("owner must finish deletion: %v", err)
			}
			if err := r.Get(testContext, client.ObjectKeyFromObject(foreign), foreign); err != nil || !foreign.DeletionTimestamp.IsZero() {
				t.Fatalf("same-name owner with different UID must be preserved: %v", err)
			}
		})
	}
}

func TestReconcileDeletionRetriesFailedCleanup(t *testing.T) {
	testContext := context.Background()
	yanet := &yanetv1alpha1.Yanet{ObjectMeta: metav1.ObjectMeta{
		Name: "y", Namespace: "yanet", UID: "owner", Finalizers: []string{yanetFinalizer},
	}}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "owned", Namespace: yanet.Namespace,
		Labels:          map[string]string{manifests.LabelYanet: yanet.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(yanet, yanetv1alpha1.GroupVersion.WithKind("Yanet"))},
	}}
	r, _ := makeReconcilerEnv(t, yanet, deployment)
	if err := r.Delete(testContext, yanet); err != nil {
		t.Fatal(err)
	}
	base := r.Client
	failure := errors.New("delete temporarily unavailable")
	r.Client = interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return failure },
	})
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}
	if _, err := r.Reconcile(testContext, request); !errors.Is(err, failure) {
		t.Fatalf("cleanup failure must be retryable: %v", err)
	}
	if err := base.Get(testContext, request.NamespacedName, yanet); err != nil || len(yanet.Finalizers) == 0 {
		t.Fatalf("failed cleanup must retain finalizer: %v", err)
	}
	if err := base.Get(testContext, client.ObjectKeyFromObject(deployment), deployment); err != nil {
		t.Fatalf("failed deletion must preserve dependent: %v", err)
	}
	r.Client = base
	if _, err := r.Reconcile(testContext, request); err != nil {
		t.Fatal(err)
	}
	if err := base.Get(testContext, request.NamespacedName, &yanetv1alpha1.Yanet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("successful retry must finish deletion: %v", err)
	}
}

func TestReconcileStopFreezesDeletion(t *testing.T) {
	y := reviewYanet()
	now := metav1.Now()
	y.DeletionTimestamp = &now
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "owned", Namespace: y.Namespace, OwnerReferences: []metav1.OwnerReference{yanetOwnerReferenceForTest()},
	}}
	r, cl := makeReconcilerEnv(t, y, d)
	cfg := minimalConfig()
	cfg.Stop = true
	setConfig(t, cl, cfg)
	if result, err := reviewReconcile(t.Context(), r, y); err != nil || result != (ctrl.Result{}) {
		t.Fatalf("stopped deletion: %+v, %v", result, err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(d), d); err != nil || !d.DeletionTimestamp.IsZero() {
		t.Fatalf("owned Deployment must remain active: %v", err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(y), y); err != nil || len(y.Finalizers) != 1 || y.Finalizers[0] != yanetFinalizer {
		t.Fatalf("stop must preserve the finalizer: %v, %v", y.Finalizers, err)
	}
}

func TestUpdateWindowLimitsSharedRolloutAcrossInstallations(t *testing.T) {
	var installations []*yanetv1alpha1.Yanet
	var objects []client.Object
	for _, pool := range []string{"east", "west", "north", "south"} {
		y := reviewInstallation(pool, "")
		y.Spec.NodeSelector = map[string]string{"pool": pool}
		installations = append(installations, y)
		objects = append(objects, y)
		for _, suffix := range []string{"-a", "-b"} {
			node := reviewNode()
			node.Name, node.Labels["pool"] = pool+suffix, pool
			objects = append(objects, node)
		}
	}
	r, cl := makeReconcilerEnv(t, objects...)
	cfg := minimalConfig()
	cfg.UpdateWindow = 300
	setConfig(t, cl, cfg)
	for _, y := range installations {
		reconcileAndRead(t, r, y)
	}
	cfg.Components.Dataplane.Image.Tag, cfg.Components.Controlplane.Image.Tag = "v2", "v2"
	setConfig(t, cl, cfg)
	checkRollout := func(wantHosts int) {
		t.Helper()
		waiting := 0
		for _, y := range installations {
			result, err := reviewReconcile(t.Context(), r, y)
			if err != nil {
				t.Fatal(err)
			}
			current := &yanetv1alpha1.Yanet{}
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(y), current); err != nil {
				t.Fatal(err)
			}
			n := len(current.Status.Sync.SyncWaiting)
			waiting += n
			if (result.RequeueAfter > 0) != (n > 0) {
				t.Fatalf("%s: waiting=%d, requeue=%v", y.Name, n, result.RequeueAfter)
			}
			progress := meta.FindStatusCondition(current.Status.Conditions, "Progressing")
			if n > 0 && (progress == nil || progress.Status != metav1.ConditionTrue || progress.Reason != "WaitingForUpdateWindow") {
				t.Fatalf("%s: expected WaitingForUpdateWindow, got %+v", y.Name, progress)
			}
		}
		// Count persisted templates, not Update calls (which include dry runs).
		changed := map[string]int{}
		deps := reviewDeployments(t, r)
		for _, d := range deps {
			switch image := d.Spec.Template.Spec.Containers[0].Image; image {
			case "dp:v2", "cp:v2":
				changed[d.Labels[manifests.LabelNode]]++
			case "dp:v1", "cp:v1":
			default:
				t.Fatalf("unexpected image %q on %s", image, d.Name)
			}
		}
		if len(deps) != 16 || len(changed) != wantHosts || waiting != 16-2*wantHosts {
			t.Fatalf("%d deployments, %d waiting, updated hosts %v, want %d hosts", len(deps), waiting, changed, wantHosts)
		}
		for host, count := range changed {
			if count != 2 {
				t.Fatalf("%s: expected both components to update, got %d", host, count)
			}
		}
	}
	checkRollout(1)
	checkRollout(1)                  // repeated watch events must not advance the rollout
	r = &YanetReconciler{Client: cl} // leader replacement, same cluster
	checkRollout(2)
	r.lock.Lock()
	r.lastUpdateTS = r.lastUpdateTS.Add(-301 * time.Second)
	r.lock.Unlock()
	checkRollout(3) // expiry admits one host and starts a fresh window
	cfg.UpdateWindow = 0
	setConfig(t, cl, cfg)
	checkRollout(8)
}
