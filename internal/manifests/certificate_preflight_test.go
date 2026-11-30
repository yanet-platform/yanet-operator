package manifests

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
)

func TestCertificateDeliveryAllowsIndependentMissingLeafSources(t *testing.T) {
	ctx := certificateBuildContext()
	ctx.Certificates.SSHTrustBundle = &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "ssh-trust"}, Key: "ca.pub"}
	ctx.Certificates.Profiles = append(ctx.Certificates.Profiles, api.CertificateProfile{Name: "acl", Component: "acl", Container: "acl", MountPath: "/etc/pki", Usage: "client"})
	var workloads []*appsv1.Deployment
	for _, component := range []*helpers.ResolvedComponent{
		{Kind: helpers.KindControlplane, Name: "controlplane", Enabled: true},
		{Kind: helpers.KindOperator, Name: "acl", Enabled: true, Containers: []helpers.ResolvedContainer{{Name: "acl"}}},
	} {
		rendered, err := RenderDeployments(ctx, component, nil)
		if err != nil {
			t.Fatal(err)
		}
		workloads = append(workloads, rendered...)
	}
	plan := BuildCertificatePlan(ctx, workloads, true)
	delivery := plan.Delivery
	if delivery == nil {
		t.Fatal("no credential delivery Deployment")
	}
	if delivery.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatal("delivery must retain its sole-writer strategy")
	}
	pod := delivery.Spec.Template.Spec
	sources := map[string]bool{}
	trust := 0
	for _, volume := range pod.Volumes {
		if source := volume.Secret; source != nil {
			sources[volume.Name] = true
			if source.Optional == nil || !*source.Optional {
				t.Errorf("missing leaf source %s blocks every role publisher", volume.Name)
			}
			if source.DefaultMode == nil || *source.DefaultMode != 0o400 || !reflect.DeepEqual(source.Items, []corev1.KeyToPath{{Key: "tls.crt", Path: "tls.crt"}, {Key: "tls.key", Path: "tls.key"}}) {
				t.Fatalf("leaf projection changed its restricted contract: %+v", source)
			}
		}
		if source := volume.ConfigMap; source != nil {
			trust++
			if source.Optional != nil && *source.Optional {
				t.Fatalf("public trust became optional: %+v", volume)
			}
		}
	}
	if len(sources) != 2 || trust != 1 || len(pod.Containers) != 2 {
		t.Fatalf("lost independent roles or required trust: %+v", pod)
	}
	for _, container := range pod.Containers {
		mounted := 0
		for _, mount := range container.VolumeMounts {
			if sources[mount.Name] {
				mounted++
				if mount.Name != "source-"+container.Name || !mount.ReadOnly || mount.MountPath != "/source" {
					t.Fatalf("publisher %s has an incorrect Secret mount: %+v", container.Name, mount)
				}
			}
		}
		if mounted != 1 {
			t.Fatalf("publisher %s has %d Secret mounts, want one at /source", container.Name, mounted)
		}
		if container.ReadinessProbe == nil || container.ReadinessProbe.Exec == nil || !slices.Contains(container.ReadinessProbe.Exec.Command, "--check") || !slices.Contains(container.ReadinessProbe.Exec.Command, "--writer-readiness") {
			t.Fatalf("publisher lost durable installed credential readiness: %+v", container)
		}
	}
}

func TestRenderDeploymentsRejectsUnsupportedNodeLabel(t *testing.T) {
	for _, node := range []string{strings.Repeat("a", 63), strings.Repeat("a", 62) + ".b", strings.Repeat("a", 63) + ".example.test.x"} {
		if problems := k8svalidation.IsDNS1123Subdomain(node); len(problems) != 0 {
			t.Fatalf("fixture must be a valid Node name: %v", problems)
		}
		for _, certificates := range []bool{false, true} {
			t.Run(fmt.Sprintf("length-%d/certificates-%t", len(node), certificates), func(t *testing.T) {
				ctx := certificateBuildContext()
				ctx.NodeName = node
				if !certificates {
					ctx.Certificates = nil
				}
				workloads, err := RenderDeployments(ctx, &helpers.ResolvedComponent{Kind: helpers.KindControlplane, Name: "controlplane", Enabled: true}, nil)
				if len(node) > 63 {
					if err == nil || !strings.Contains(err.Error(), "unsupported Node name") || !strings.Contains(err.Error(), node) || workloads != nil {
						t.Fatalf("unsupported label must fail before returning manifests: workloads=%v err=%v", workloads, err)
					}
					return
				}
				if err != nil || len(workloads) != 1 {
					t.Fatalf("supported boundary Node failed: %v", err)
				}
				if workloads[0].Labels[LabelNode] != node {
					t.Fatal("supported Node lost its exact ownership label")
				}
				assertExactNodePin(t, &workloads[0].Spec.Template.Spec, node)
			})
		}
	}
}
