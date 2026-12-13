package controller

import (
	"testing"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestReconcileAnnouncerStatus(t *testing.T) {
	for _, placement := range []string{"standalone", "sidecar"} {
		t.Run(placement, func(t *testing.T) {
			y, node := reviewYanet(), reviewNode()
			r, _ := makeReconcilerEnv(t, y, node)
			cfg := minimalConfig()
			role := "announcer"
			if placement == "standalone" {
				cfg.Components.Operators = []api.OperatorSpec{{Name: role, Listeners: &[]api.OperatorListener{}, Containers: []api.OperatorContainer{
					{Name: "speaker", Image: api.ImageRef{Name: "speaker"}},
					{Name: "exporter", Image: api.ImageRef{Name: "exporter"}},
				}}}
				cfg.BoxTypes[0].Operators = map[string]api.BoxOperator{role: {}}
			} else {
				role = "dataplane"
				cfg = sidecarConfig()
				cfg.Components.Dataplane.Sidecars = append(cfg.Components.Dataplane.Sidecars,
					api.SidecarSpec{Name: "announcer", Image: api.ImageRef{Name: "speaker"}})
				cfg.BoxTypes[0].Components.Dataplane.Sidecars["announcer"] = api.BoxDataplaneSidecar{}
			}
			setConfig(t, r.Client, cfg)
			check := func(want string) {
				t.Helper()
				reconcileAndRead(t, r, y)
				if got := y.Status.Announcer; got != want {
					t.Fatalf("announcer = %q, want %q", got, want)
				}
			}
			check("Stopped") // A synced Deployment has no running Pod yet.
			d := transitionDeployment(t, r, role)
			d.UID = "deployment-uid" // The fake API server does not assign UIDs.
			if err := r.Update(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			set := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: y.Namespace, UID: "set-uid",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
				Spec: appsv1.ReplicaSetSpec{Template: d.Spec.Template}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: y.Namespace, Labels: d.Spec.Template.Labels,
				Finalizers: []string{"test.example/drain"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
				Spec: d.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			pod.Spec.NodeName = node.Name
			running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			if placement == "standalone" {
				// An HTTP exporter can precede the primary after a patch.
				cs := pod.Spec.Containers
				cs[0], cs[1] = cs[1], cs[0]
				cs[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8081}}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "exporter", State: running}, {Name: "speaker", State: running}}
			} else {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "dataplane", State: running}}
				for _, c := range pod.Spec.InitContainers {
					pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{Name: c.Name, State: running})
				}
			}
			foreign := pod.DeepCopy()
			foreign.Name = "old-set-pod"
			foreign.OwnerReferences[0].UID = "replaced-set"
			for _, obj := range []client.Object{set, foreign} {
				if err := r.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			check("Stopped")
			if err := r.Create(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			check("Running")
			// The speaker is last in each fixture; the other containers stay up.
			setSpeaker := func(state corev1.ContainerState) {
				t.Helper()
				statuses := pod.Status.ContainerStatuses
				if placement == "sidecar" {
					statuses = pod.Status.InitContainerStatuses
				}
				statuses[len(statuses)-1].State = state
				if err := r.Status().Update(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
			}
			crashed := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
			setSpeaker(crashed)
			check("Stopped")
			setSpeaker(running)
			other := reviewNode()
			other.Name = "second-node"
			if err := r.Create(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			check("Partial")
			y.Spec.AutoSync, y.Spec.Enabled = helpers.PtrFalse(), helpers.PtrFalse()
			if err := r.Update(t.Context(), y); err != nil {
				t.Fatal(err)
			}
			if placement == "standalone" {
				cfg.Components.Operators[0].Containers[0].Name = "next-speaker"
				setConfig(t, r.Client, cfg)
			}
			check("Running") // Report-only disable and rename leave the old process running.
			setSpeaker(crashed)
			check("Off")
			if placement == "standalone" {
				// With both names changed the old HTTP exporter is not evidence of a live speaker.
				cfg.Components.Operators[0].Containers[1].Name = "next-exporter"
				setConfig(t, r.Client, cfg)
				check("Unknown")
			}
			setSpeaker(running)
			if err := r.Delete(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			check("Off")
			got := &appsv1.Deployment{}
			if err := r.Get(t.Context(), client.ObjectKeyFromObject(d), got); err != nil {
				t.Fatal(err)
			}
			if got.ResourceVersion != d.ResourceVersion {
				t.Fatal("observing announcer transitions rewrote the original Deployment")
			}
		})
	}
}
