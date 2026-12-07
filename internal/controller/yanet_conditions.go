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
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// computeConditions produces the standard kubebuilder conditions
// for a Yanet resource based on the freshly aggregated SyncStatus
// and a set of operator names that were declared in the boxType but
// missing from the components.operators[] palette.
//
// Conditions:
//   - Available: True when there is no Error and no OutOfSync.
//   - Progressing: True when SyncWaiting is non-empty (the
//     UpdateWindow throttle or credential prerequisites are delaying a node).
//   - Degraded: True when Error is non-empty or operators are
//     declared but missing.
//   - Ready: aggregate (Available && !Degraded && !Progressing).
//
// Existing conditions that are already at the desired Status with the
// same Reason/Message are kept verbatim so LastTransitionTime stays
// stable.
func computeConditions(yanet *yanetv1alpha1.Yanet, missingOperators map[string]struct{}) []metav1.Condition {
	now := metav1.Now()
	gen := yanet.Generation
	sync := yanet.Status.Sync

	// Available --------------------------------------------------
	avail := metav1.Condition{
		Type:               "Available",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             "AllSynced",
		Message:            "All deployments are in sync",
	}
	if len(sync.Error) > 0 {
		avail.Status = metav1.ConditionFalse
		avail.Reason = "SyncError"
		avail.Message = fmt.Sprintf("Errors syncing deployments: %v", sync.Error)
	} else if len(sync.OutOfSync) > 0 {
		avail.Status = metav1.ConditionFalse
		avail.Reason = "OutOfSync"
		avail.Message = fmt.Sprintf("Deployments out of sync (autoSync=false): %v", sync.OutOfSync)
	}

	// Progressing ------------------------------------------------
	prog := metav1.Condition{
		Type:               "Progressing",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             "Idle",
		Message:            "No updates in progress",
	}
	if len(sync.SyncWaiting) > 0 {
		prog.Status = metav1.ConditionTrue
		prog.Reason = "WaitingForUpdateWindow"
		prog.Message = fmt.Sprintf("Waiting for UpdateWindow: %v", sync.SyncWaiting)
		var credentials, window []string
		for _, node := range yanet.Status.NodesStatus {
			for name, state := range node.Deployments {
				switch state {
				case syncWaitingCredentials:
					credentials = append(credentials, name)
				case "sync-waiting":
					window = append(window, name)
				}
			}
		}
		if len(credentials) > 0 {
			sort.Strings(credentials)
			prog.Reason = "WaitingForCredentials"
			prog.Message = fmt.Sprintf("Waiting for certificate issuance or durable delivery: %v", credentials)
			if len(window) > 0 {
				sort.Strings(window)
				prog.Reason = "WaitingForPrerequisites"
				prog.Message += fmt.Sprintf("; waiting for UpdateWindow: %v", window)
			}
		}
	}

	// Degraded ---------------------------------------------------
	deg := metav1.Condition{
		Type:               "Degraded",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             "Healthy",
		Message:            "No errors detected",
	}
	switch {
	case len(missingOperators) > 0:
		names := make([]string, 0, len(missingOperators))
		for n := range missingOperators {
			names = append(names, n)
		}
		sort.Strings(names)
		deg.Status = metav1.ConditionTrue
		deg.Reason = "OperatorMissing"
		deg.Message = fmt.Sprintf("BoxType references operators missing from palette: %v", names)
	case len(sync.Error) > 0:
		deg.Status = metav1.ConditionTrue
		deg.Reason = "SyncError"
		deg.Message = fmt.Sprintf("Errors syncing deployments: %v", sync.Error)
	}

	// Ready: True iff Available=True && Progressing=False && Degraded=False
	ready := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: gen,
		LastTransitionTime: now,
		Reason:             "AllChecksPassed",
		Message:            "Yanet is ready",
	}
	if avail.Status != metav1.ConditionTrue || prog.Status == metav1.ConditionTrue || deg.Status == metav1.ConditionTrue {
		ready.Status = metav1.ConditionFalse
		ready.Reason = "NotReady"
		ready.Message = "See Available/Progressing/Degraded conditions"
	}

	out := []metav1.Condition{avail, prog, deg, ready}
	return mergeConditions(yanet.Status.Conditions, out, now)
}

// setConditionsDegraded is a fast-path used by error-out branches that bail
// before the full reconcile completes. It marks the resource Degraded and
// explicitly clears Ready so an earlier healthy status cannot remain stale.
func setConditionsDegraded(yanet *yanetv1alpha1.Yanet, reason, message string) {
	now := metav1.Now()
	deg := metav1.Condition{
		Type:               "Degraded",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: yanet.Generation,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            message,
	}
	ready := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: yanet.Generation,
		LastTransitionTime: now,
		Reason:             "NotReady",
		Message:            "See Degraded condition",
	}
	yanet.Status.Conditions = mergeConditions(yanet.Status.Conditions, []metav1.Condition{deg, ready}, now)
}

// mergeConditions overlays new conditions onto existing ones, keeping
// LastTransitionTime stable when (Status, Reason) did not change for
// a given Type.
func mergeConditions(existing, fresh []metav1.Condition, now metav1.Time) []metav1.Condition {
	byType := make(map[string]metav1.Condition, len(existing))
	for _, c := range existing {
		byType[c.Type] = c
	}
	out := make([]metav1.Condition, 0, len(fresh)+len(existing))
	seen := map[string]struct{}{}
	for _, nc := range fresh {
		if old, ok := byType[nc.Type]; ok {
			if old.Status == nc.Status && old.Reason == nc.Reason {
				nc.LastTransitionTime = old.LastTransitionTime
			}
		}
		out = append(out, nc)
		seen[nc.Type] = struct{}{}
	}
	// Preserve any pre-existing condition Types that were not
	// overwritten by the fresh slice (defensive: keeps custom
	// conditions written elsewhere alive).
	for _, oc := range existing {
		if _, ok := seen[oc.Type]; !ok {
			out = append(out, oc)
		}
	}
	_ = now
	return out
}

// collectPods lists Pods labelled as ours, groups their names by phase and
// reports the dataplane image tags of running Pods. An empty result is fine
// and merely means no Pod has been scheduled yet.
func collectPods(
	ctx context.Context,
	cl client.Client,
	yanet *yanetv1alpha1.Yanet,
) (pods map[corev1.PodPhase][]string, version string, err error) {
	list := &corev1.PodList{}
	if err := cl.List(ctx, list,
		client.InNamespace(yanet.Namespace),
		client.MatchingLabels{manifests.LabelYanet: yanet.Name},
	); err != nil {
		return nil, "", fmt.Errorf("list Pods for Yanet %s/%s: %w", yanet.Namespace, yanet.Name, err)
	}
	pods = map[corev1.PodPhase][]string{}
	tags := map[string]struct{}{}
	for i := range list.Items {
		p := &list.Items[i]
		pods[p.Status.Phase] = append(pods[p.Status.Phase], p.Name)
		if p.Status.Phase != corev1.PodRunning || p.Labels[manifests.LabelComponent] != string(helpers.KindDataplane) {
			continue
		}
		for _, container := range p.Spec.Containers {
			if container.Name == yanetv1alpha1.DataplaneContainerName {
				if tag := imageTag(container.Image); tag != "" {
					tags[tag] = struct{}{}
				}
			}
		}
	}
	for k := range pods {
		sort.Strings(pods[k])
	}
	return pods, strings.Join(slices.Sorted(maps.Keys(tags)), ","), nil
}

// imageTag returns the tag of an image reference without its digest.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	name := image[strings.LastIndex(image, "/")+1:]
	if _, tag, found := strings.Cut(name, ":"); found {
		return tag
	}
	return ""
}
