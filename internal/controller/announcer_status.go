package controller

import (
	"context"
	"fmt"
	"slices"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const announcerRole = "announcer"

func hasAnnouncer(labels map[string]string) bool {
	component := labels[manifests.LabelComponent]
	return component == announcerRole || (component == string(helpers.KindDataplane) &&
		labels[manifests.OperatorMembershipLabel(announcerRole)] == announcerRole)
}

// Only running or ambiguous candidates need an ownership lookup.
func announcerPodState(pod *corev1.Pod, cfg *api.YanetConfigSpec) string {
	if !pod.DeletionTimestamp.IsZero() || pod.Spec.NodeName == "" || !hasAnnouncer(pod.Labels) {
		return ""
	}
	if pod.Labels[manifests.LabelComponent] == announcerRole {
		if pod.Status.Phase != corev1.PodRunning || len(pod.Spec.Containers) == 0 {
			return ""
		}
		name := announcerPrimary(pod, cfg)
		if name == "" {
			return "Unknown"
		}
		if containerRunning(pod.Status.ContainerStatuses, name) {
			return "Running"
		}
		return ""
	}
	// A native sidecar can already run while the dataplane is still starting.
	if (pod.Status.Phase == corev1.PodRunning || pod.Status.Phase == corev1.PodPending) &&
		containerRunning(pod.Status.InitContainerStatuses, manifests.SidecarContainerName(announcerRole)) {
		return "Running"
	}
	return ""
}

// The first declared container is the primary. Match by name, not port or
// status order: patches can reorder containers and helpers can expose HTTP.
// After a rename, identify an older primary only if excluding known helpers
// leaves one candidate. Guessing by position can report a healthy exporter.
func announcerPrimary(pod *corev1.Pod, cfg *api.YanetConfigSpec) string {
	var known []api.OperatorContainer
	if op, err := helpers.FindOperator(cfg, announcerRole); err == nil {
		known = op.Containers
	}
	var previous string
	candidates := 0
	for _, c := range pod.Spec.Containers {
		if len(known) > 0 && c.Name == known[0].Name {
			return c.Name
		}
		if !slices.ContainsFunc(known, func(container api.OperatorContainer) bool { return c.Name == container.Name }) {
			previous = c.Name
			candidates++
		}
	}
	if candidates != 1 {
		return ""
	}
	return previous
}

// Labels select candidates. Check the cached controller chain so another
// installation or an old ReplicaSet with a reused name cannot supply a green row.
func podOwnedByYanet(ctx context.Context, reader client.Reader, pod *corev1.Pod, y *api.Yanet) (bool, error) {
	deployment := &appsv1.Deployment{}
	var child client.Object = pod
	for _, parent := range []struct {
		kind string
		obj  client.Object
	}{{"ReplicaSet", &appsv1.ReplicaSet{}}, {"Deployment", deployment}} {
		ref := metav1.GetControllerOfNoCopy(child)
		if ref == nil || ref.APIVersion != appsv1.SchemeGroupVersion.String() || ref.Kind != parent.kind || ref.UID == "" {
			return false, nil
		}
		key := client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}
		if err := reader.Get(ctx, key, parent.obj, client.UnsafeDisableDeepCopy); err != nil {
			return false, client.IgnoreNotFound(fmt.Errorf("read %s %s for Pod %s: %w", parent.kind, key, pod.Name, err))
		}
		if parent.obj.GetUID() != ref.UID {
			return false, nil
		}
		child = parent.obj
	}
	return controlledByYanet(deployment, y), nil
}

// Compare node identities, not counts: duplicate Pods on one node cannot
// compensate for a missing announcer on another. Live processes win over a
// requested disable until the Pods actually drain.
func announcerStatus(plan *installationPlan, running sets.Set[string]) string {
	for node, workloads := range plan.workloadsByNode {
		if running.Has(node) {
			continue
		}
		for _, workload := range workloads {
			d := workload.deployment
			if !deploymentReplicasAreZero(d) && hasAnnouncer(d.Spec.Template.Labels) {
				if running.Len() == 0 {
					return "Stopped"
				}
				return "Partial"
			}
		}
	}
	if running.Len() > 0 {
		return "Running"
	}
	return "Off"
}
