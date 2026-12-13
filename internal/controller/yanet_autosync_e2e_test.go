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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
)

var _ = Describe("AutoSync behavior", func() {
	It("reports missing workloads, then syncs both nodes and their patched dataplanes when enabled", func() {
		const ns = "e2e-autosync-v2"
		testContext := context.Background()
		ensureNamespace(testContext, ns)
		spec := minimalConfigSpec()
		// Kubernetes requires CPU or memory alongside hugepage reservations.
		spec.Patches = []api.NamedPatch{{Name: "resources", Patch: runtime.RawExtension{
			Raw: []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"dataplane","resources":{"limits":{"memory":"1Gi"}}}]}}}}`),
		}}}
		spec.BoxTypes[0].Components.Dataplane.Patches = []string{"resources"}
		config := &api.YanetConfig{ObjectMeta: metav1.ObjectMeta{Name: api.YanetConfigName}, Spec: spec}
		Expect(k8sClient.Create(testContext, config)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(testContext, config)).To(Succeed()) })

		selector := map[string]string{"e2e-autosync": "yes"}
		for _, name := range []string{"autosync-a", "autosync-b"} {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: selector},
				Status:     corev1.NodeStatus{Capacity: corev1.ResourceList{"hugepages-1Gi": resource.MustParse("10Gi")}},
			}
			Expect(k8sClient.Create(testContext, node)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(testContext, node)).To(Succeed()) })
		}
		yanet := &api.Yanet{
			ObjectMeta: metav1.ObjectMeta{Name: "autosync", Namespace: ns},
			Spec:       api.YanetSpec{BoxType: "release", NodeSelector: selector, AutoSync: helpers.PtrFalse()},
		}
		Expect(k8sClient.Create(testContext, yanet)).To(Succeed())
		DeferCleanup(func() {
			cleanupYanet(testContext, ns)
			cleanupDeployments(testContext, ns)
			cleanupServices(testContext, ns)
		})

		key := client.ObjectKeyFromObject(yanet)
		Eventually(func() (int, error) {
			current := &api.Yanet{}
			err := k8sClient.Get(testContext, key, current)
			return len(current.Status.Sync.OutOfSync), err
		}, 15*time.Second, 500*time.Millisecond).Should(Equal(4))
		Consistently(func() (int, error) {
			return countDeployments(testContext, ns)
		}, 3*time.Second, 500*time.Millisecond).Should(Equal(0))

		Expect(k8sClient.Get(testContext, key, yanet)).To(Succeed())
		yanet.Spec.AutoSync = helpers.PtrBool(true)
		Expect(k8sClient.Update(testContext, yanet)).To(Succeed())
		Eventually(func(g Gomega) {
			current := &api.Yanet{}
			g.Expect(k8sClient.Get(testContext, key, current)).To(Succeed())
			g.Expect(current.Status.NodesStatus).To(HaveLen(2))
			g.Expect(current.Status.NodesStatus).To(HaveKey("autosync-a"))
			g.Expect(current.Status.NodesStatus).To(HaveKey("autosync-b"))
			g.Expect(current.Status.Services).To(ConsistOf("yanet-release-controlplane-numa0"))
			deps := &appsv1.DeploymentList{}
			g.Expect(k8sClient.List(testContext, deps, client.InNamespace(ns))).To(Succeed())
			g.Expect(deps.Items).To(HaveLen(4))
			var names, dataplanes []string
			for _, dep := range deps.Items {
				names = append(names, dep.Name)
				if dep.Labels[manifests.LabelComponent] == "dataplane" {
					dataplanes = append(dataplanes, dep.Labels[manifests.LabelNode])
					limits := dep.Spec.Template.Spec.Containers[0].Resources.Limits
					g.Expect(limits.Memory().String()).To(Equal("1Gi"))
				}
			}
			g.Expect(dataplanes).To(ConsistOf("autosync-a", "autosync-b"))
			g.Expect(current.Status.Sync.OutOfSync).To(BeEmpty())
			g.Expect(current.Status.Sync.Synced).To(ConsistOf(names))
		}, 15*time.Second, 500*time.Millisecond).Should(Succeed())
	})
})
