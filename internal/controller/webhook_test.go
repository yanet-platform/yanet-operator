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
	"fmt"
	"strings"

	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Webhook integration suite. The webhook server runs in-process and the
// apiserver was configured with the ValidatingWebhookConfiguration from
// config/webhook/manifests.yaml (see suite_test.go). Every Create here
// actually round-trips through admission.
//
// We never write CRs to a real cluster in these tests, but envtest is
// close enough to catch:
//   - missing WithValidator() registration (today's bug),
//   - broken validation logic,
//   - shape mismatches between the webhook manifest and the served path.

const whTestNS = "default"

// expectWebhookRejection asserts the apiserver returned an admission
// error containing `wantSubstr` (case-insensitive). We use Invalid as
// a guard against accidentally matching network/TLS errors.
func expectWebhookRejection(err error, wantSubstr string) {
	GinkgoHelper()
	ExpectWithOffset(1, err).To(HaveOccurred())
	ExpectWithOffset(1, apierrors.IsInvalid(err) ||
		strings.Contains(err.Error(), "admission webhook") ||
		strings.Contains(err.Error(), "denied the request"),
	).To(BeTrue(), "expected admission error, got: %v", err)
	if wantSubstr != "" {
		ExpectWithOffset(1, strings.ToLower(err.Error())).
			To(ContainSubstring(strings.ToLower(wantSubstr)))
	}
}

// minimalConfigSpec builds the smallest YanetConfig spec that the
// webhook accepts: cp + dp components, one boxType referencing both.
func minimalConfigSpec() yanetv1alpha1.YanetConfigSpec {
	spec := minimalConfig()
	spec.Patches = nil
	return spec
}

var _ = Describe("Validating webhooks", func() {

	// -----------------------------------------------------------
	// v1alpha1 — YanetConfig
	// -----------------------------------------------------------
	Context("v1alpha1 YanetConfig", func() {
		It("rejects a non-canonical singleton name", func() {
			cfg := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "other"},
				Spec:       minimalConfigSpec(),
			}
			expectWebhookRejection(k8sClient.Create(ctx, cfg), "metadata.name")
		})

		It("accepts a well-formed config", func() {
			cfg := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       minimalConfigSpec(),
			}
			Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cfg)).To(Succeed())
		})

		It("rejects duplicate ordered sidecar names", func() {
			s := minimalConfigSpec()
			s.Components.Dataplane.Sidecars = []yanetv1alpha1.SidecarSpec{
				{Name: "duplicate", Image: yanetv1alpha1.ImageRef{Name: "test"}},
				{Name: "duplicate", Image: yanetv1alpha1.ImageRef{Name: "test"}},
			}
			cfg := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       s,
			}
			expectWebhookRejection(k8sClient.Create(ctx, cfg), "duplicates a role")
		})

		It("rejects a boxType referencing an undeclared patch", func() {
			s := minimalConfigSpec()
			s.BoxTypes[0].Components.Controlplane = &yanetv1alpha1.BoxComponent{
				Patches: []string{"does-not-exist"},
			}
			cfg := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       s,
			}
			expectWebhookRejection(k8sClient.Create(ctx, cfg), "patch")
		})

		It("rejects a boxType with duplicate name", func() {
			s := minimalConfigSpec()
			s.BoxTypes = append(s.BoxTypes, s.BoxTypes[0])
			cfg := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       s,
			}
			expectWebhookRejection(k8sClient.Create(ctx, cfg), "duplicated")
		})

	})

	// -----------------------------------------------------------
	// v1alpha1 — Yanet
	// -----------------------------------------------------------
	Context("v1alpha1 Yanet", func() {
		// One YanetConfig with a "release" boxType is required for
		// the cross-reference check in the Yanet webhook.
		var cfg *yanetv1alpha1.YanetConfig

		BeforeEach(func() {
			cfg = &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       minimalConfigSpec(),
			}
			_ = k8sClient.Delete(ctx, cfg) // tolerate leftover
			Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, cfg)
		})

		It("accepts a Yanet referencing an existing boxType", func() {
			cr := &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{Name: "v2-valid", Namespace: whTestNS},
				Spec: yanetv1alpha1.YanetSpec{
					BoxType: "release", NodeSelector: map[string]string{"kubernetes.io/hostname": "nonexistent-node-no-match"}, AutoSync: helpers.PtrBool(false),
				},
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
		})

		It("rejects an unknown boxType", func() {
			cr := &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{Name: "v2-unknown-box", Namespace: whTestNS},
				Spec:       yanetv1alpha1.YanetSpec{BoxType: "does-not-exist", NodeSelector: map[string]string{"kubernetes.io/hostname": "test-node"}},
			}
			expectWebhookRejection(k8sClient.Create(ctx, cr), "boxType")
		})

		It("forbids changing boxType on update", func() {
			cr := &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{Name: "v2-immutable", Namespace: whTestNS},
				Spec:       yanetv1alpha1.YanetSpec{BoxType: "release"},
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, cr) }()

			// Retry on optimistic-concurrency conflicts caused by the
			// Yanet reconciler updating status concurrently — we want
			// the webhook verdict, not a 409 from the API server.
			key := client.ObjectKeyFromObject(cr)
			Eventually(func() error {
				fresh := &yanetv1alpha1.Yanet{}
				if err := k8sClient.Get(ctx, key, fresh); err != nil {
					return err
				}
				fresh.Spec.BoxType = "another"
				err := k8sClient.Update(ctx, fresh)
				if err == nil {
					return fmt.Errorf("update unexpectedly succeeded")
				}
				if apierrors.IsConflict(err) {
					return err // retry
				}
				// Any other error (expected: admission denial) — stop retrying.
				Expect(err.Error()).To(ContainSubstring("immutable"))
				return nil
			}, "5s", "100ms").Should(Succeed())
		})
	})
})

// validBoxComponents returns a BoxComponents wiring both controlplane
// and dataplane, satisfying the webhook contract that every boxType
// must wire at least these two hardcoded components.
func validBoxComponents() yanetv1alpha1.BoxComponents {
	return yanetv1alpha1.BoxComponents{
		Controlplane: &yanetv1alpha1.BoxComponent{},
		Dataplane:    &yanetv1alpha1.BoxDataplane{},
	}
}

var _ = Describe("Webhook Validation E2E Tests", func() {
	testContext := context.Background()

	Context("YanetConfig validation", func() {
		It("Should reject YanetConfig with duplicate patch names", func() {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: yanetv1alpha1.YanetConfigName,
				},
				Spec: yanetv1alpha1.YanetConfigSpec{
					Components: yanetv1alpha1.ComponentsSpec{
						Controlplane: yanetv1alpha1.ControlplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
						},
						Dataplane: yanetv1alpha1.DataplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
						},
					},
					Patches: []yanetv1alpha1.NamedPatch{
						{Name: "patch1", Patch: runtime.RawExtension{Raw: []byte(`{}`)}},
						{Name: "patch1", Patch: runtime.RawExtension{Raw: []byte(`{}`)}}, // Duplicate!
					},
					BoxTypes: []yanetv1alpha1.BoxType{{
						Name:       "test",
						Components: validBoxComponents(),
					}},
				},
			}

			err := k8sClient.Create(testContext, config)
			Expect(err).Should(HaveOccurred())
		})

		It("Should reject YanetConfig with an invalid sidecar image", func() {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: yanetv1alpha1.YanetConfigName,
				},
				Spec: yanetv1alpha1.YanetConfigSpec{
					Components: yanetv1alpha1.ComponentsSpec{
						Controlplane: yanetv1alpha1.ControlplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
						},
						Dataplane: yanetv1alpha1.DataplaneSpec{
							Image:    yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
							Sidecars: []yanetv1alpha1.SidecarSpec{{Name: "missing-image"}},
						},
					},
					BoxTypes: []yanetv1alpha1.BoxType{{
						Name:       "test",
						Components: validBoxComponents(),
					}},
				},
			}

			err := k8sClient.Create(testContext, config)
			Expect(err).Should(HaveOccurred())
		})

	})

	Context("Immutability validation", func() {
		var config *yanetv1alpha1.YanetConfig
		var yanet *yanetv1alpha1.Yanet

		BeforeEach(func() {
			// Clean up any leftover resources from previous tests
			oldYanet := &yanetv1alpha1.Yanet{}
			if err := k8sClient.Get(testContext, client.ObjectKey{Name: "immutable-yanet", Namespace: "default"}, oldYanet); err == nil {
				_ = k8sClient.Delete(testContext, oldYanet)
				// Wait for deletion to complete
				Eventually(func() (bool, error) {
					err := k8sClient.Get(testContext, client.ObjectKey{Name: "immutable-yanet", Namespace: "default"}, oldYanet)
					return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
				}, 10*time.Second, 500*time.Millisecond).Should(BeTrue())
			}

			oldConfig := &yanetv1alpha1.YanetConfig{}
			if err := k8sClient.Get(testContext, client.ObjectKey{Name: yanetv1alpha1.YanetConfigName}, oldConfig); err == nil {
				_ = k8sClient.Delete(testContext, oldConfig)
				// Wait for deletion to complete
				Eventually(func() (bool, error) {
					err := k8sClient.Get(testContext, client.ObjectKey{Name: yanetv1alpha1.YanetConfigName}, oldConfig)
					return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
				}, 10*time.Second, 500*time.Millisecond).Should(BeTrue())
			}

			// Create YanetConfig with two boxTypes (both must wire CP+DP)
			config = &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: yanetv1alpha1.YanetConfigName,
				},
				Spec: yanetv1alpha1.YanetConfigSpec{
					Components: yanetv1alpha1.ComponentsSpec{
						Controlplane: yanetv1alpha1.ControlplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
						},
						Dataplane: yanetv1alpha1.DataplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
						},
					},
					BoxTypes: []yanetv1alpha1.BoxType{
						{
							Name:       "box-a",
							Components: validBoxComponents(),
						},
						{
							Name:       "box-b",
							Components: validBoxComponents(),
						},
					},
				},
			}
			Expect(k8sClient.Create(testContext, config)).Should(Succeed())

			// Create Yanet (no matching node ⇒ no deployments spawned)
			yanet = &yanetv1alpha1.Yanet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "immutable-yanet",
					Namespace: "default",
				},
				Spec: yanetv1alpha1.YanetSpec{
					BoxType: "box-a",
					NodeSelector: map[string]string{
						"kubernetes.io/hostname": "nonexistent-node-no-match",
					},
					AutoSync: helpers.PtrBool(false),
				},
			}
			Expect(k8sClient.Create(testContext, yanet)).Should(Succeed())
		})

		AfterEach(func() {
			if yanet != nil {
				_ = k8sClient.Delete(testContext, yanet)
			}
			if config != nil {
				_ = k8sClient.Delete(testContext, config)
			}
		})

		It("Should reject update to immutable boxType field", func() {
			// Get current yanet
			current := &yanetv1alpha1.Yanet{}
			Expect(k8sClient.Get(testContext, client.ObjectKey{Name: "immutable-yanet", Namespace: "default"}, current)).Should(Succeed())

			// Try to change boxType
			current.Spec.BoxType = "box-b"

			err := k8sClient.Update(testContext, current)
			Expect(err).Should(HaveOccurred())
		})

		It("Should allow update to mutable fields", func() {
			// Retry update to handle conflicts from concurrent status updates
			Eventually(func() error {
				// Get fresh copy each time
				current := &yanetv1alpha1.Yanet{}
				if err := k8sClient.Get(testContext, client.ObjectKey{Name: "immutable-yanet", Namespace: "default"}, current); err != nil {
					return err
				}

				// Change mutable field (nodeSelector), keep no-match to avoid deployments
				current.Spec.NodeSelector = map[string]string{
					"kubernetes.io/hostname": "another-nonexistent-node",
				}

				return k8sClient.Update(testContext, current)
			}, 10*time.Second, 500*time.Millisecond).Should(Succeed())
		})
	})

	Context("Patch reference validation", func() {
		It("Should reject YanetConfig with boxType referencing non-existent patch", func() {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: yanetv1alpha1.YanetConfigName,
				},
				Spec: yanetv1alpha1.YanetConfigSpec{
					Components: yanetv1alpha1.ComponentsSpec{
						Controlplane: yanetv1alpha1.ControlplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
						},
						Dataplane: yanetv1alpha1.DataplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
						},
					},
					Patches: []yanetv1alpha1.NamedPatch{
						{Name: "existing-patch", Patch: runtime.RawExtension{Raw: []byte(`{}`)}},
					},
					BoxTypes: []yanetv1alpha1.BoxType{{
						Name: "test",
						Components: yanetv1alpha1.BoxComponents{
							Controlplane: &yanetv1alpha1.BoxComponent{
								Patches: []string{"non-existent-patch"}, // Invalid reference!
							},
							Dataplane: &yanetv1alpha1.BoxDataplane{},
						},
					}},
				},
			}

			err := k8sClient.Create(testContext, config)
			Expect(err).Should(HaveOccurred())
		})

		It("Should accept YanetConfig with valid patch references", func() {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: yanetv1alpha1.YanetConfigName,
				},
				Spec: yanetv1alpha1.YanetConfigSpec{
					Components: yanetv1alpha1.ComponentsSpec{
						Controlplane: yanetv1alpha1.ControlplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "cp", Tag: "v1"},
						},
						Dataplane: yanetv1alpha1.DataplaneSpec{
							Image: yanetv1alpha1.ImageRef{Name: "dp", Tag: "v1"},
						},
					},
					Patches: []yanetv1alpha1.NamedPatch{
						{
							Name: "my-patch",
							Patch: runtime.RawExtension{
								Raw: []byte(`{"spec":{"template":{"metadata":{"annotations":{"test":"value"}}}}}`),
							},
						},
					},
					BoxTypes: []yanetv1alpha1.BoxType{{
						Name: "test",
						Components: yanetv1alpha1.BoxComponents{
							Controlplane: &yanetv1alpha1.BoxComponent{
								Patches: []string{"my-patch"}, // Valid reference
							},
							Dataplane: &yanetv1alpha1.BoxDataplane{},
						},
					}},
				},
			}

			Expect(k8sClient.Create(testContext, config)).Should(Succeed())

			// Cleanup
			Expect(k8sClient.Delete(testContext, config)).Should(Succeed())
		})
	})
})
