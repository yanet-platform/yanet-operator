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
	"testing"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestInstallationReconcilesAfterPaletteChange(t *testing.T) {
	cfg := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	cfg.Spec.BoxTypes[0].Name = "previous"
	yanet := reviewYanet()
	r, _ := makeReconcilerEnv(t, cfg, yanet, reviewNode())
	if result, err := reviewReconcile(t.Context(), r, yanet); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("installation should wait for its box type: %+v, %v", result, err)
	}
	setConfig(t, r.Client, minimalConfig())
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(cfg), cfg); err != nil {
		t.Fatal(err)
	}
	requests := r.mapConfigToYanets(t.Context(), cfg)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(yanet) {
		t.Fatalf("unexpected requests: %+v", requests)
	}
	if result, err := r.Reconcile(t.Context(), requests[0]); err != nil || result.RequeueAfter != 0 {
		t.Fatalf("installation should reconcile with the new box type: %+v, %v", result, err)
	}
}

func TestInstallationWaitsAfterStoppedPaletteIsDeleted(t *testing.T) {
	cfg := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	cfg.Spec.Stop = true
	yanet := reviewYanet()
	r, _ := makeReconcilerEnv(t, cfg, yanet)
	if result, err := reviewReconcile(t.Context(), r, yanet); err != nil || result.RequeueAfter != 0 {
		t.Fatalf("installation should be paused without requeue: %+v, %v", result, err)
	}
	if err := r.Delete(t.Context(), cfg); err != nil {
		t.Fatalf("delete config: %v", err)
	}
	requests := r.mapConfigToYanets(t.Context(), cfg)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(yanet) {
		t.Fatalf("config deletion must enqueue the installation, got %+v", requests)
	}
	if result, err := r.Reconcile(t.Context(), requests[0]); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("installation should wait for a new config: %+v, %v", result, err)
	}
}
