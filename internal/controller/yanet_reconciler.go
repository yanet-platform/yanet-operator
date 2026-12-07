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
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const yanetFinalizer = "yanet.yanet-platform.io/finalizer"

const syncWaitingCredentials = "sync-waiting (credentials)"

// A joined error is retryable contention only when every leaf is a conflict.
// Checking IsConflict on the join itself can hide a different API failure.
func onlyConflicts(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if !onlyConflicts(child) {
				return false
			}
		}
		return len(joined.Unwrap()) > 0
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return onlyConflicts(wrapped)
	}
	return apierrors.IsConflict(err)
}

// updateStatus fetches the latest version of the Yanet CR and
// applies the given mutator to its in-memory copy, then writes Status
// via Status().Update wrapped in retry.RetryOnConflict to handle the
// 409 Conflict that occurs when another writer (or another replica)
// changed the resourceVersion in between Get and Update.
//
// The mutator MUST only mutate the .Status subtree; spec mutations
// will be silently dropped because we use the status subresource.
//
// On success the original `yanet` argument's Status is also synced to
// the freshly written values so downstream code observing the local
// object sees the same state as the API server.
func (r *YanetReconciler) updateStatus(
	ctx context.Context,
	yanet *yanetv1alpha1.Yanet,
	mutate func(*yanetv1alpha1.Yanet),
) error {
	key := types.NamespacedName{Name: yanet.Name, Namespace: yanet.Namespace}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &yanetv1alpha1.Yanet{}
		if err := r.Client.Get(ctx, key, fresh); err != nil {
			return err
		}
		previousStatus := fresh.Status.DeepCopy()
		mutate(fresh)
		if apiequality.Semantic.DeepEqual(previousStatus, &fresh.Status) {
			yanet.Status = fresh.Status
			yanet.ResourceVersion = fresh.ResourceVersion
			return nil
		}
		if err := r.checkGlobalStop(); err != nil {
			return err
		}
		if err := r.Status().Update(ctx, fresh); err != nil {
			return err
		}
		yanet.Status = fresh.Status
		yanet.ResourceVersion = fresh.ResourceVersion
		return nil
	})
}

// reconcileYanet prepares the installation, resolves a complete plan before
// applying node workloads, then prunes orphans and publishes observations.
func (r *YanetReconciler) reconcileYanet(ctx context.Context, yanet *yanetv1alpha1.Yanet) (result ctrl.Result, reconcileErr error) {
	defer func() {
		if errors.Is(reconcileErr, errGlobalStop) || r.checkGlobalStop() != nil {
			result, reconcileErr = ctrl.Result{}, nil
		}
	}()
	logger := log.FromContext(ctx).WithValues("yanet", yanet.Name, "namespace", yanet.Namespace)

	cfg, result, err := r.prepareInstallation(ctx, yanet, logger)
	if cfg == nil || err != nil {
		return result, err
	}
	plan, result, err := r.resolveInstallation(ctx, yanet, cfg, logger)
	if plan == nil || err != nil {
		return result, err
	}
	progress := applyProgress{
		desired: newDesiredSet(), missingOperators: make(map[string]struct{}),
		certificatesIssued: true, credentialsDelivered: true,
	}
	nodesStatus := make(map[string]yanetv1alpha1.NodeStatus, len(plan.nodes))
	for i := range plan.nodes {
		node := &plan.nodes[i]
		status, err := r.applyNode(ctx, yanet, plan, node, &progress, logger)
		if err != nil {
			return ctrl.Result{}, err
		}
		nodesStatus[node.Name] = status
	}
	return r.finishInstallation(ctx, yanet, plan, nodesStatus, &progress, logger)
}

func (r *YanetReconciler) prepareInstallation(ctx context.Context, yanet *yanetv1alpha1.Yanet, logger logr.Logger) (*yanetv1alpha1.YanetConfigSpec, ctrl.Result, error) {
	// Global stop is a strict freeze, including finalizer and deletion writes.
	if _, err := r.GlobalConfig.Refresh(ctx, r.Client); err != nil {
		return nil, ctrl.Result{}, fmt.Errorf("read YanetConfig before reconcile: %w", err)
	}
	cfgSpec, configLoaded := r.GlobalConfig.Get()
	if configLoaded && cfgSpec.Stop {
		logger.Info("YanetConfig.spec.stop is true, skipping reconcile")
		return nil, ctrl.Result{}, nil
	}

	// Finalizer / deletion handling ----------------------------
	if !yanet.DeletionTimestamp.IsZero() {
		result, err := r.handleYanetDeletion(ctx, yanet, logger)
		return nil, result, err
	}
	installationEnabled := helpers.BoolValue(yanet.Spec.Enabled, true)
	autoSync := helpers.BoolValue(yanet.Spec.AutoSync, false)
	if configLoaded && !installationEnabled && autoSync {
		if _, err := helpers.FindBoxType(&cfgSpec, yanet.Spec.BoxType); err != nil {
			drainErr := r.drainExistingDeployments(ctx, yanet)
			statusErr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
				setConditionsDegraded(fresh, "BoxTypeNotFound", err.Error())
				setCertificateConditionsUnknown(fresh, cfgSpec.Certificates != nil, "BoxTypeNotFound", err.Error())
			})
			return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, errors.Join(drainErr, statusErr)
		}
	}
	if !controllerutil.ContainsFinalizer(yanet, yanetFinalizer) {
		controllerutil.AddFinalizer(yanet, yanetFinalizer)
		if err := r.checkGlobalStop(); err != nil {
			return nil, ctrl.Result{}, err
		}
		if err := r.Update(ctx, yanet); err != nil {
			logger.Error(err, "failed to add finalizer")
			return nil, ctrl.Result{}, err
		}
		// Explicitly schedule the follow-up rather than relying only on the
		// finalizer update's watch event. A short delay gives the cache time to
		// observe the write without treating successful initialization as an error.
		return nil, ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}

	// spec.enabled is a "scale-to-zero" switch, not a reconcile
	// pause. The reconciler keeps rendering Deployments/Services
	// (so the user can inspect generated specs and so patches still
	// take effect) but forces replicas=0 on every Deployment when
	// the CR is disabled. To fully freeze the operator's view of a
	// CR — keep existing Deployments untouched, including any hand
	// edits — use spec.autoSync=false instead.
	if !configLoaded {
		logger.Info("YanetConfig snapshot is empty; requeue")
		if r.Recorder != nil && r.checkGlobalStop() == nil {
			r.Recorder.Eventf(yanet, nil, corev1.EventTypeWarning, "ConfigNotLoaded", "Reconcile",
				"YanetConfig snapshot is empty; reconcile is paused")
		}
		if uerr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			setConditionsDegraded(fresh, "ConfigNotLoaded", "YanetConfig snapshot is empty")
		}); uerr != nil {
			logger.Info("status update failed (continuing)", "error", uerr)
		}
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return &cfgSpec, ctrl.Result{}, nil
}

type installationPlan struct {
	cfg               *yanetv1alpha1.YanetConfigSpec
	enabled, autoSync bool
	nodes             []corev1.Node
	wired             []helpers.ComponentRef
	owner             metav1.OwnerReference
	pullPolicy        corev1.PullPolicy
	updateWindow      time.Duration
	online            onlinePolicyPlan
	servicePlans      map[string]manifests.ServicePlan
	certificatePlans  map[string]manifests.CertificatePlan
	workloadsByNode   map[string][]renderedWorkload
}

func (r *YanetReconciler) resolveInstallation(ctx context.Context, yanet *yanetv1alpha1.Yanet, cfg *yanetv1alpha1.YanetConfigSpec, logger logr.Logger) (*installationPlan, ctrl.Result, error) {
	installationEnabled := helpers.BoolValue(yanet.Spec.Enabled, true)
	autoSync := helpers.BoolValue(yanet.Spec.AutoSync, false)
	// Resolve the selected box before validating per-installation overrides and
	// surface a distinct "BoxTypeNotFound" reason on the status (the
	// downstream EnabledComponentsForBox would otherwise conflate
	// missing boxType with a malformed one under "BoxTypeInvalid").
	box, err := helpers.FindBoxType(cfg, yanet.Spec.BoxType)
	if err != nil {
		logger.Error(err, "boxType resolution failed")
		if r.Recorder != nil && r.checkGlobalStop() == nil {
			r.Recorder.Eventf(yanet, nil, corev1.EventTypeWarning, "BoxTypeNotFound", "Reconcile",
				"boxType %q not found in YanetConfig: %v", yanet.Spec.BoxType, err)
		}
		if uerr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			setConditionsDegraded(fresh, "BoxTypeNotFound", err.Error())
			setCertificateConditionsUnknown(fresh, cfg.Certificates != nil, "BoxTypeNotFound", err.Error())
		}); uerr != nil {
			logger.Info("status update failed (continuing)", "error", uerr)
		}
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	overrideErr := yanetv1alpha1.ValidateEffectiveYanetComponentOverrides(
		yanet.Spec.Components,
		&cfg.Components,
		box,
	)
	if overrideErr != nil {
		logger.Error(overrideErr, "component override validation failed")
		if r.Recorder != nil && r.checkGlobalStop() == nil {
			r.Recorder.Eventf(
				yanet,
				nil,
				corev1.EventTypeWarning,
				"OverridesInvalid",
				"Reconcile",
				"component overrides are invalid: %v",
				overrideErr,
			)
		}
		if uerr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			setConditionsDegraded(fresh, "OverridesInvalid", overrideErr.Error())
		}); uerr != nil {
			logger.Info("status update failed (continuing)", "error", uerr)
		}
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	wired, err := helpers.EnabledComponentsForBox(cfg, yanet.Spec.BoxType)
	if err != nil {
		logger.Error(err, "could not enumerate boxType components")
		if r.Recorder != nil && r.checkGlobalStop() == nil {
			r.Recorder.Eventf(yanet, nil, corev1.EventTypeWarning, "BoxTypeInvalid", "Reconcile",
				"boxType %q has invalid components: %v", yanet.Spec.BoxType, err)
		}
		if uerr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			setConditionsDegraded(fresh, "BoxTypeInvalid", err.Error())
		}); uerr != nil {
			logger.Info("status update failed (continuing)", "error", uerr)
		}
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	nodes, err := r.listNodesForYanet(ctx, yanet)
	if err != nil {
		logger.Error(err, "node listing failed")
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if len(nodes) == 0 {
		logger.Info("no nodes matched spec.nodeSelector; nothing to do")
	}
	registry := manifests.NewPatchRegistry(cfg.Patches)
	owner := metav1.OwnerReference{
		APIVersion:         yanet.APIVersion,
		Kind:               yanet.Kind,
		Name:               yanet.Name,
		UID:                yanet.UID,
		Controller:         helpers.PtrTrue(),
		BlockOwnerDeletion: helpers.PtrTrue(),
	}
	if owner.APIVersion == "" {
		owner.APIVersion = yanetv1alpha1.GroupVersion.String()
		owner.Kind = "Yanet"
	}

	updateWindow := time.Duration(cfg.UpdateWindow) * time.Second
	pullPolicy := cfg.Images.PullPolicy
	if pullPolicy == "" {
		pullPolicy = corev1.PullIfNotPresent
	}

	servicePlans, certificatePlans, workloadsByNode, preflightErr := r.preflightResources(
		ctx, cfg, yanet, nodes, wired, installationEnabled, pullPolicy, owner, registry,
	)
	var online onlinePolicyPlan
	if preflightErr == nil {
		if conflictErr := r.validateExclusiveNodes(ctx, yanet, nodes); conflictErr != nil {
			logger.Error(conflictErr, "node selection conflict")
			if r.Recorder != nil && r.checkGlobalStop() == nil {
				r.Recorder.Eventf(yanet, nil, corev1.EventTypeWarning, "NodeSelectionConflict", "Reconcile", "%v", conflictErr)
			}
			statusErr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
				setConditionsDegraded(fresh, "NodeSelectionConflict", conflictErr.Error())
				setCertificateConditionsUnknown(fresh, cfg.Certificates != nil, "NodeSelectionConflict", conflictErr.Error())
			})
			var cleanupErr error
			var nodeConflict *nodeSelectionConflict
			if autoSync && errors.As(conflictErr, &nodeConflict) {
				cleanupErr = r.pruneConflictingDeployments(ctx, yanet, nodeConflict, logger)
			}
			return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, errors.Join(statusErr, cleanupErr)
		}
	}
	if preflightErr == nil && installationEnabled {
		preflightErr = r.verifyOnlinePolicyTargets(ctx, yanet, workloadsByNode)
		if preflightErr == nil && cfg.Certificates != nil {
			online, preflightErr = r.prepareOnlinePolicy(ctx, yanet,
				certificatesForWiredComponents(cfg.Certificates, wired), nodes, certificatePlans)
		}
	}
	if preflightErr != nil {
		logger.Error(preflightErr, "resource preflight failed")
		if r.Recorder != nil && r.checkGlobalStop() == nil {
			r.Recorder.Eventf(yanet, nil, corev1.EventTypeWarning, "ResourcePreflightFailed", "Reconcile", "%v", preflightErr)
		}
		statusErr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			setConditionsDegraded(fresh, "ResourcePreflightFailed", preflightErr.Error())
			setCertificateConditionsUnknown(fresh, cfg.Certificates != nil, "ResourcePreflightFailed", preflightErr.Error())
		})
		var releaseErr error
		var unavailable *sshPolicyUnavailableError
		if autoSync && errors.As(preflightErr, &unavailable) {
			releaseErr = r.pruneReleasedOnlineNodes(ctx, yanet, logger)
		}
		return nil, ctrl.Result{RequeueAfter: 30 * time.Second}, errors.Join(preflightErr, statusErr, releaseErr)
	}
	return &installationPlan{
		cfg: cfg, enabled: installationEnabled, autoSync: autoSync,
		nodes: nodes, wired: wired, owner: owner, pullPolicy: pullPolicy,
		updateWindow: updateWindow, online: online, servicePlans: servicePlans,
		certificatePlans: certificatePlans, workloadsByNode: workloadsByNode,
	}, ctrl.Result{}, nil
}

type applyProgress struct {
	desired                                                                desiredSet
	syncWaiting                                                            bool
	earliestRequeue                                                        time.Duration
	certificatesIssued, credentialsDelivered, certificateObservationFailed bool
	missingOperators                                                       map[string]struct{}
	reconcileErrs                                                          []error
}

func (p *applyProgress) requeueAtMost(delay time.Duration) {
	if delay > 0 && (p.earliestRequeue == 0 || delay < p.earliestRequeue) {
		p.earliestRequeue = delay
	}
}

func nodeBuildContext(yanet *yanetv1alpha1.Yanet, node *corev1.Node, cfg *yanetv1alpha1.YanetConfigSpec, certificates *yanetv1alpha1.CertificateManagementSpec, pullPolicy corev1.PullPolicy, owner metav1.OwnerReference) (manifests.BuildContext, error) {
	return manifests.WithRuntimeNetwork(manifests.BuildContext{
		YanetName: yanet.Name, Namespace: yanet.Namespace, BoxType: yanet.Spec.BoxType,
		NodeName: node.Name, NodeUID: string(node.UID), NodeAllocatable: node.Status.Allocatable,
		Certificates: certificates, PullPolicy: pullPolicy, PullSecrets: cfg.Images.PullSecrets, OwnerRef: owner,
	}, cfg, &yanet.Spec)
}

func (r *YanetReconciler) applyNode(ctx context.Context, yanet *yanetv1alpha1.Yanet, plan *installationPlan, node *corev1.Node, progress *applyProgress, logger logr.Logger) (yanetv1alpha1.NodeStatus, error) {
	ns := yanetv1alpha1.NodeStatus{
		NodeName:    node.Name,
		Deployments: map[string]string{},
	}
	buildCtx, err := nodeBuildContext(yanet, node, plan.cfg, plan.cfg.Certificates, plan.pullPolicy, plan.owner)
	if err != nil {
		return ns, err
	}
	credentialsReady := r.applyNodeCredentials(ctx, yanet, plan, node, &ns, progress, logger)
	r.applyNodeComponents(ctx, yanet, plan, node, buildCtx, credentialsReady, &ns, progress, logger)
	return ns, nil
}

func (r *YanetReconciler) applyNodeCredentials(ctx context.Context, yanet *yanetv1alpha1.Yanet, plan *installationPlan, node *corev1.Node, ns *yanetv1alpha1.NodeStatus, progress *applyProgress, logger logr.Logger) bool {
	certificatePlan := plan.certificatePlans[node.Name]
	if delivery := certificatePlan.PolicyDelivery; delivery != nil {
		progress.desired.Deployments[delivery.Name] = struct{}{}
		progress.desired.ConfigMaps[manifests.PolicyConfigMapName(string(yanet.UID), string(node.UID))] = struct{}{}
		if !plan.enabled {
			state, drainErr := r.drainCredentialWorkload(ctx, delivery, plan.autoSync)
			ns.Deployments[delivery.Name] = state
			if drainErr != nil {
				progress.reconcileErrs = append(progress.reconcileErrs, drainErr)
			}
		} else {
			drift, projectionErr := r.applyOnlinePolicy(ctx, yanet, node, plan.online, plan.autoSync)
			state := "error"
			if projectionErr != nil {
				// The projected volume cannot attest Kubernetes ownership.
				// Do not launch a writer against a rejected object.
				progress.reconcileErrs = append(progress.reconcileErrs, projectionErr)
			} else {
				var applyErr error
				state, _, applyErr = r.applyDeployment(ctx, delivery, plan.autoSync, 0, node.Name, logger)
				if applyErr != nil {
					progress.reconcileErrs = append(progress.reconcileErrs, applyErr)
				}
				if drift && state == "synced" {
					state = "out-of-sync (policy projection)"
				}
			}
			ns.Deployments[delivery.Name] = state
		}
	}
	credentialsReady, certErr := r.applyCertificates(ctx, yanet, certificatePlan, plan.autoSync)
	progress.certificatesIssued = progress.certificatesIssued && credentialsReady && certErr == nil
	if certErr != nil {
		progress.certificateObservationFailed = true
		progress.credentialsDelivered = false
		progress.reconcileErrs = append(progress.reconcileErrs, certErr)
		ns.Deployments["credential-delivery"] = "error"
	}
	for _, certificate := range certificatePlan.Certificates {
		progress.desired.Certificates[certificate.GetName()] = struct{}{}
	}
	if delivery := certificatePlan.Delivery; delivery != nil {
		progress.desired.Deployments[delivery.Name] = struct{}{}
		if !plan.enabled {
			progress.credentialsDelivered = false
			state, drainErr := r.drainCredentialWorkload(ctx, delivery, plan.autoSync)
			ns.Deployments[delivery.Name] = state
			if drainErr != nil {
				progress.reconcileErrs = append(progress.reconcileErrs, drainErr)
			}
		} else if plan.enabled && (!credentialsReady || certErr != nil) {
			// Wait for desired issuance before changing credential delivery.
			progress.credentialsDelivered = false
			state := syncWaitingCredentials
			if !plan.autoSync {
				state = "out-of-sync (credentials)"
			}
			if certErr != nil {
				state = "error"
			}
			ns.Deployments[delivery.Name] = state
			progress.syncWaiting = plan.autoSync || progress.syncWaiting
			progress.requeueAtMost(5 * time.Second)
		} else {
			state, requeue, applyErr := r.applyDeployment(ctx, delivery, plan.autoSync, plan.updateWindow, node.Name, logger)
			if applyErr != nil {
				progress.reconcileErrs = append(progress.reconcileErrs, applyErr)
			}
			ready, readyErr := r.certificateDeliveryReady(ctx, delivery)
			progress.credentialsDelivered = progress.credentialsDelivered && ready && readyErr == nil && state == "synced" && applyErr == nil
			if readyErr != nil {
				progress.reconcileErrs = append(progress.reconcileErrs, readyErr)
			}
			credentialsReady = credentialsReady && ready && state == "synced" && certErr == nil && applyErr == nil
			if state == "synced" && !credentialsReady && plan.enabled {
				state = syncWaitingCredentials
			}
			ns.Deployments[delivery.Name] = state
			if state == "sync-waiting" || state == syncWaitingCredentials {
				progress.syncWaiting = true
				if requeue == 0 {
					requeue = 5 * time.Second
				}
			}
			progress.requeueAtMost(requeue)
		}
	}

	return credentialsReady
}

func (r *YanetReconciler) applyNodeComponents(ctx context.Context, yanet *yanetv1alpha1.Yanet, plan *installationPlan, node *corev1.Node, buildCtx manifests.BuildContext, credentialsReady bool, ns *yanetv1alpha1.NodeStatus, progress *applyProgress, logger logr.Logger) {
	for _, ref := range plan.wired {
		rc, rerr := helpers.ResolveBoxComponent(plan.cfg, &yanet.Spec, ref.Kind, ref.OperatorName)
		if rerr != nil {
			logger.Error(rerr, "resolve failed", "kind", ref.Kind, "operator", ref.OperatorName)
			progress.reconcileErrs = append(progress.reconcileErrs, rerr)
			continue
		}
		if rc == nil {
			if ref.OperatorName != "" {
				progress.missingOperators[ref.OperatorName] = struct{}{}
			}
			continue
		}
		if rc.IsColocated() {
			continue
		}
		rc.Enabled = rc.Enabled && plan.enabled

		// Apply the preflighted workloads.
		var deployments []*appsv1.Deployment
		for _, workload := range plan.workloadsByNode[node.Name] {
			if workload.component.Kind == rc.Kind && workload.component.Name == rc.Name {
				deployments = append(deployments, workload.deployment)
				progress.desired.Deployments[workload.deployment.Name] = struct{}{}
			}
		}
		// Pruning must use desired names, even when an apply fails.
		for name := range manifests.InlineConfigMaps(buildCtx, rc) {
			progress.desired.ConfigMaps[name] = struct{}{}
		}
		_, configDrift, cmErr := r.applyInlineConfigMaps(ctx, yanet, buildCtx, rc, plan.autoSync)
		if cmErr != nil {
			progress.reconcileErrs = append(progress.reconcileErrs, cmErr)
			continue
		}
		for _, d := range deployments {
			if ref.Kind == helpers.KindControlplane {
				ns.NumaCount++
			}
			normalizeDeploymentReplicas(d, rc.Enabled, plan.enabled)
			if !plan.enabled && plan.cfg.Certificates != nil {
				// Drain existing workloads without replacing their templates.
				state, drainErr := r.drainCredentialWorkload(ctx, d, plan.autoSync)
				ns.Deployments[d.Name] = state
				progress.desired.Deployments[d.Name] = struct{}{}
				if drainErr != nil {
					progress.reconcileErrs = append(progress.reconcileErrs, drainErr)
				}
				continue
			}
			if manifests.RequiresCertificateDelivery(d) && !credentialsReady && d.Spec.Replicas != nil && *d.Spec.Replicas > 0 {
				// Preserve an existing workload while issuance/delivery is pending.
				// Scale-to-zero and cleanup never wait for a certificate.
				state := syncWaitingCredentials
				if !plan.autoSync {
					state = "out-of-sync (credentials)"
				}
				ns.Deployments[d.Name] = state
				progress.desired.Deployments[d.Name] = struct{}{}
				progress.syncWaiting = plan.autoSync || progress.syncWaiting
				progress.requeueAtMost(5 * time.Second)
				continue
			}
			state, requeue, applyErr := r.applyDeployment(ctx, d, plan.autoSync, plan.updateWindow, node.Name, logger)
			if configDrift && state == "synced" {
				state = "out-of-sync (inline config)"
			}
			ns.Deployments[d.Name] = state
			progress.desired.Deployments[d.Name] = struct{}{}
			if applyErr != nil {
				progress.reconcileErrs = append(progress.reconcileErrs, applyErr)
			}
			if state == "sync-waiting" {
				progress.syncWaiting = true
			}
			if requeue > 0 {
				if r.Recorder != nil && r.checkGlobalStop() == nil {
					r.Recorder.Eventf(yanet, nil, corev1.EventTypeNormal, "UpdateThrottled", "Update",
						"Deployment %s waiting %s for UpdateWindow on node %s",
						d.Name, requeue.String(), node.Name)
				}
				progress.requeueAtMost(requeue)
			}
		}
	}
}

func (r *YanetReconciler) finishInstallation(ctx context.Context, yanet *yanetv1alpha1.Yanet, plan *installationPlan, nodesStatus map[string]yanetv1alpha1.NodeStatus, state *applyProgress, logger logr.Logger) (ctrl.Result, error) {
	// Shared Services are reconciled by YanetConfigReconciler. Keep the
	// expected names in this installation's status.
	serviceNames := make([]string, 0, len(plan.servicePlans))
	for name := range plan.servicePlans {
		serviceNames = append(serviceNames, name)
	}
	sort.Strings(serviceNames)
	pods, version, podErr := collectPods(ctx, r.Client, yanet)
	if podErr != nil {
		state.reconcileErrs = append(state.reconcileErrs, podErr)
		// Preserve the last observation when the API could not be read.
		pods, version = yanet.Status.Pods, yanet.Status.Version
	}
	setCertificateConditions(yanet, plan.cfg.Certificates != nil, state.certificatesIssued, state.credentialsDelivered)
	reportFailure := func(err error) (ctrl.Result, error) {
		setInstallationObservations(yanet, nodesStatus, serviceNames, pods, version)
		setConditionsDegraded(yanet, "ReconcileFailed", err.Error())
		desiredStatus := yanet.Status
		statusErr := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
			fresh.Status = desiredStatus
		})
		return ctrl.Result{RequeueAfter: 30 * time.Second}, errors.Join(err, statusErr)
	}
	if len(state.reconcileErrs) > 0 {
		reconcileErr := errors.Join(state.reconcileErrs...)
		if !state.certificateObservationFailed && onlyConflicts(reconcileErr) {
			// A stale API/cache observation is not an installation failure.
			logger.V(1).Info("Resource version changed while applying workloads; retrying")
			return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
		}
		return reportFailure(reconcileErr)
	}

	// 8. Orphan cleanup ----------------------------------------
	pruned, err := r.pruneOrphans(ctx, yanet, state.desired, plan.autoSync, logger)
	if err != nil {
		err = fmt.Errorf("prune orphans: %w", err)
	}
	for _, deployment := range pruned.RetainedDeployments {
		nodeName := deployment.Labels[manifests.LabelNode]
		ns := nodesStatus[nodeName]
		ns.NodeName = nodeName
		if ns.Deployments == nil {
			ns.Deployments = make(map[string]string)
		}
		ns.Deployments[deployment.Name] = "out-of-sync (orphan)"
		nodesStatus[nodeName] = ns
	}
	yanetOrphansPruned.WithLabelValues(yanet.Name, yanet.Namespace).Add(float64(pruned.Deleted))
	if pruned.Deleted > 0 && r.Recorder != nil && r.checkGlobalStop() == nil {
		r.Recorder.Eventf(yanet, nil, corev1.EventTypeNormal, "OrphanPruned", "Cleanup",
			"Requested deletion of %d orphan resources no longer in desired set", pruned.Deleted)
	}
	if err != nil {
		logger.Error(err, "reconcile incomplete after orphan cleanup")
		return reportFailure(err)
	}

	// 9. Status -------------------------------------------------
	setInstallationObservations(yanet, nodesStatus, serviceNames, pods, version)
	yanet.Status.Conditions = computeConditions(yanet, state.missingOperators)
	if len(pruned.RetainedConfigMaps) > 0 {
		sort.Strings(pruned.RetainedConfigMaps)
		setConditionsDegraded(yanet, "OrphansRetained", fmt.Sprintf("ConfigMaps retained with autoSync=false: %v", pruned.RetainedConfigMaps))
	}
	if len(pruned.RetainedCertificates) > 0 {
		setConditionsDegraded(yanet, "OrphansRetained", fmt.Sprintf("Certificates retained with autoSync=false: %v", pruned.RetainedCertificates))
	}

	// metrics: deployments out-of-sync counter
	outOfSyncCount := len(yanet.Status.Sync.OutOfSync) + len(yanet.Status.Sync.Error)
	yanetDeploymentsOutOfSync.WithLabelValues(yanet.Name, yanet.Namespace).Set(float64(outOfSyncCount))

	desiredStatus := yanet.Status
	if err := r.updateStatus(ctx, yanet, func(fresh *yanetv1alpha1.Yanet) {
		fresh.Status = desiredStatus
	}); err != nil {
		logger.Error(err, "status update failed")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if state.syncWaiting {
		if state.earliestRequeue == 0 {
			state.earliestRequeue = plan.updateWindow
		}
		return ctrl.Result{RequeueAfter: state.earliestRequeue}, nil
	}
	return ctrl.Result{}, nil
}

func setInstallationObservations(yanet *yanetv1alpha1.Yanet, nodes map[string]yanetv1alpha1.NodeStatus, services []string, pods map[corev1.PodPhase][]string, version string) {
	yanet.Status.NodesStatus = nodes
	yanet.Status.Services = services
	yanet.Status.Sync = aggregateSyncStatus(nodes)
	yanet.Status.Pods = pods
	yanet.Status.Version = version
}

// preflightResources resolves and validates every effective component
// before any resource is changed. This prevents a conflicting Service name
// from being applied for one component while another component advertises the
// same name with a different selector or port set.
func (r *YanetReconciler) preflightResources(
	ctx context.Context,
	cfg *yanetv1alpha1.YanetConfigSpec,
	yanet *yanetv1alpha1.Yanet,
	nodes []corev1.Node,
	wired []helpers.ComponentRef,
	installationEnabled bool,
	pullPolicy corev1.PullPolicy,
	owner metav1.OwnerReference,
	registry manifests.PatchRegistry,
) (
	plans map[string]manifests.ServicePlan,
	certificatePlans map[string]manifests.CertificatePlan,
	workloadsByNode map[string][]renderedWorkload,
	preflightErr error,
) {
	plans = make(map[string]manifests.ServicePlan)
	certificatePlans = make(map[string]manifests.CertificatePlan)
	if err := yanetv1alpha1.ValidateCertificates(cfg.Certificates, &cfg.Components); err != nil {
		return nil, nil, nil, err
	}
	if cfg.Certificates != nil && !r.ManageCertificates {
		return nil, nil, nil, fmt.Errorf("certificates require --manage-certificates")
	}
	boxCertificates := certificatesForWiredComponents(cfg.Certificates, wired)
	workloadsByNode = make(map[string][]renderedWorkload, len(nodes))
	deploymentNames := make(map[client.ObjectKey]string)
	collided := make(map[string]struct{})
	var preflightErrs []error
	addServicePlans := func(buildCtx manifests.BuildContext, component *helpers.ResolvedComponent, location string) {
		declared, err := helpers.ResolveBoxServiceComponent(cfg, yanet.Spec.BoxType, component.Kind, component.Name)
		if err != nil {
			preflightErrs = append(preflightErrs, fmt.Errorf("resolve Service for %s %s: %w", component.Name, location, err))
			return
		}
		for _, plan := range manifests.BuildServices(buildCtx, declared) {
			if err := plan.Validate(); err != nil {
				preflightErrs = append(preflightErrs, fmt.Errorf("validate Service for %s %s: %w", component.Name, location, err))
				continue
			}
			if _, conflict := collided[plan.Name]; conflict {
				continue
			}
			if existing, duplicate := plans[plan.Name]; duplicate &&
				!apiequality.Semantic.DeepEqual(existing, plan) {
				delete(plans, plan.Name)
				collided[plan.Name] = struct{}{}
				preflightErrs = append(preflightErrs,
					fmt.Errorf("components generate conflicting Service plans named %q", plan.Name))
				continue
			}
			plans[plan.Name] = plan
		}
	}

	for i := range nodes {
		node := &nodes[i]
		var workloads []renderedWorkload
		buildCtx, err := nodeBuildContext(yanet, node, cfg, boxCertificates, pullPolicy, owner)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, ref := range wired {
			rc, err := helpers.ResolveBoxComponent(cfg, &yanet.Spec, ref.Kind, ref.OperatorName)
			if err != nil {
				preflightErrs = append(preflightErrs, fmt.Errorf("resolve %s on node %s: %w", ref.Kind, node.Name, err))
				continue
			}
			if rc == nil {
				continue
			}
			rc.Enabled = rc.Enabled && installationEnabled
			deployments, err := manifests.RenderDeployments(buildCtx, rc, registry)
			if err != nil {
				preflightErrs = append(preflightErrs, fmt.Errorf("build %s on node %s: %w", rc.Name, node.Name, err))
				continue
			}
			if ref.Kind == helpers.KindControlplane && rc.Enabled && installationEnabled && len(deployments) == 0 {
				preflightErrs = append(preflightErrs,
					fmt.Errorf("controlplane has no enabled NUMA domain on node %s", node.Name))
				continue
			}
			for _, deployment := range deployments {
				normalizeDeploymentReplicas(deployment, rc.Enabled, installationEnabled)
				if rc.Kind == helpers.KindDataplane && deployment.Spec.Replicas != nil && *deployment.Spec.Replicas > 1 {
					preflightErrs = append(preflightErrs, fmt.Errorf("deployment %s is a node-pinned dataplane workload with %d replicas", deployment.Name, *deployment.Spec.Replicas))
				}
				workloads = append(workloads, renderedWorkload{deployment: deployment, component: rc})
			}
			addServicePlans(buildCtx, rc, "on node "+node.Name)
		}
		workloadsByNode[node.Name] = workloads
		var deployments []*appsv1.Deployment
		for _, workload := range workloads {
			deployments = append(deployments, workload.deployment)
		}
		certificatePlans[node.Name] = manifests.BuildCertificatePlan(buildCtx, deployments, installationEnabled)
		// Certificate planning mutates consumer Pods and generates writers.
		// Validate those final Pods, not only the pre-certificate rendering.
		if delivery := certificatePlans[node.Name].Delivery; delivery != nil {
			deployments = append(deployments, delivery)
		}
		if delivery := certificatePlans[node.Name].PolicyDelivery; delivery != nil {
			deployments = append(deployments, delivery)
		}
		for _, deployment := range deployments {
			key := client.ObjectKeyFromObject(deployment)
			if other, exists := deploymentNames[key]; exists {
				preflightErrs = append(preflightErrs, fmt.Errorf("duplicate Deployment %s generated on nodes %s and %s", key, other, node.Name))
			} else {
				deploymentNames[key] = node.Name
			}
			if err := manifests.ValidateComposedPod(deployment); err != nil {
				preflightErrs = append(preflightErrs, fmt.Errorf("validate final deployment %s: %w", deployment.Name, err))
			}
		}
	}
	if len(nodes) == 0 {
		buildCtx := manifests.BuildContext{
			Namespace: yanet.Namespace,
			BoxType:   yanet.Spec.BoxType,
		}
		for _, ref := range wired {
			component, err := helpers.ResolveBoxComponent(cfg, &yanet.Spec, ref.Kind, ref.OperatorName)
			if err != nil {
				preflightErrs = append(preflightErrs, fmt.Errorf("resolve %s without matched nodes: %w", ref.Kind, err))
				continue
			}
			if component != nil {
				addServicePlans(buildCtx, component, "without matched nodes")
			}
		}
	}
	if len(preflightErrs) > 0 {
		return nil, nil, nil, errors.Join(preflightErrs...)
	}
	if err := r.validateOperatorPlacementTransition(ctx, yanet, nodes, workloadsByNode); err != nil {
		return nil, nil, nil, err
	}
	return plans, certificatePlans, workloadsByNode, nil
}

//+kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch

func podMayUseNode(pod *corev1.PodSpec, node *corev1.Node, nodeHint string) bool {
	if pod.NodeName != "" {
		return pod.NodeName == node.Name
	}
	// Trust required name affinity only when every viable term has the same
	// exact pin. User hostname constraints and template labels cannot move it.
	if pod.Affinity != nil && pod.Affinity.NodeAffinity != nil {
		if required := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
			for _, term := range required.NodeSelectorTerms {
				if len(term.MatchFields) == 0 && len(term.MatchExpressions) == 0 {
					continue
				}
				for _, field := range term.MatchFields {
					if field.Key == "metadata.name" && field.Operator == corev1.NodeSelectorOpIn && len(field.Values) == 1 &&
						manifests.HasExactNodePin(pod, field.Values[0]) {
						return field.Values[0] == node.Name
					}
				}
				break // A common exact pin would be present in this term.
			}
		}
	}
	// An ambiguous/missing pin is still a potential producer. A template label
	// may supply supporting legacy evidence, but is not a scheduling constraint.
	return nodeHint == node.Name || labels.SelectorFromSet(pod.NodeSelector).Matches(labels.Set(node.Labels))
}

func normalizeDeploymentReplicas(deployment *appsv1.Deployment, componentEnabled, installationEnabled bool) {
	if componentEnabled && installationEnabled {
		return
	}
	zero := int32(0)
	deployment.Spec.Replicas = &zero
}

// handleYanetDeletion runs cleanup on a Yanet whose
// DeletionTimestamp is set, then removes the finalizer to allow the
// CR to be reaped. Cleanup is the same prune-with-empty-desired-set
// path as steady-state pruning, only here we pass autoSync=true so
// it actually deletes regardless of the spec's AutoSync flag.
func (r *YanetReconciler) handleYanetDeletion(
	ctx context.Context,
	yanet *yanetv1alpha1.Yanet,
	logger logr.Logger,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(yanet, yanetFinalizer) {
		// Nothing to do, GC will reap the CR.
		return ctrl.Result{}, nil
	}
	logger.Info("Yanet is being deleted, running cleanup")
	if r.Recorder != nil && r.checkGlobalStop() == nil {
		r.Recorder.Eventf(yanet, nil, corev1.EventTypeNormal, "Cleanup", "Finalize",
			"Running cleanup before deletion")
	}
	// Pass an empty desired set ⇒ everything labelled as ours
	// becomes an orphan and is deleted.
	if _, err := r.pruneOrphans(ctx, yanet, newDesiredSet(), true, logger); err != nil {
		// Bubble up: do not snip the finalizer when cleanup
		// failed — the next reconcile retries.
		logger.Error(err, "cleanup failed; finalizer kept for retry")
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}
	// A successful Delete only starts garbage collection. Keep the node claim
	// until foreground deletion has also terminated the ReplicaSets and Pods.
	deployments := &appsv1.DeploymentList{}
	if err := r.List(ctx, deployments, client.InNamespace(yanet.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for i := range deployments.Items {
		if controlledByYanet(&deployments.Items[i], yanet) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	controllerutil.RemoveFinalizer(yanet, yanetFinalizer)
	if err := r.checkGlobalStop(); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Update(ctx, yanet); err != nil {
		// A conflict must retry; it does not mean our finalizer was removed.
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to remove finalizer")
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

var errGlobalStop = errors.New("YanetConfig.spec.stop is true")

// checkGlobalStop rechecks the kill switch immediately before a write, not
// only when rendering begins. Do not hold the snapshot lock across API calls:
// the config watcher must remain able to publish a stop while a call is blocked.
// An API request already in flight cannot be withdrawn by this guard.
func (r *YanetReconciler) checkGlobalStop() error {
	if r.GlobalConfig.Stopped() {
		return errGlobalStop
	}
	return nil
}

// listNodesForYanet lists the nodes that match Yanet.spec.nodeSelector.
// An empty selector matches all nodes. Cordon changes scheduling, not ownership:
// excluding unschedulable nodes would prune their existing workloads as orphans.
func (r *YanetReconciler) listNodesForYanet(ctx context.Context, yanet *yanetv1alpha1.Yanet) ([]corev1.Node, error) {
	nodes := &corev1.NodeList{}
	if err := r.Client.List(ctx, nodes, client.MatchingLabels(yanet.Spec.NodeSelector)); err != nil {
		return nil, err
	}
	return nodes.Items, nil
}

func (r *YanetReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// deploymentClaimNode requires agreement of the immutable workload selector
// and placement. Mutable Deployment labels are not evidence of release.
// Empty means ambiguous: retain occupancy but don't delete by node identity.
func deploymentClaimNode(d *appsv1.Deployment) string {
	if d.Spec.Selector == nil {
		return ""
	}
	name := d.Spec.Selector.MatchLabels[manifests.LabelNode]
	if name == "" {
		return ""
	}
	pod := &d.Spec.Template.Spec
	if pod.NodeName != "" {
		if pod.NodeName == name {
			return name
		}
		return ""
	}
	if manifests.HasExactNodePin(pod, name) || pod.NodeSelector[corev1.LabelHostname] == name {
		return name
	}
	return ""
}

func deploymentClaimsNode(d *appsv1.Deployment, node *corev1.Node) bool {
	name := deploymentClaimNode(d)
	if name == "" || name == node.Name {
		return true
	}
	if d.Spec.Template.Spec.NodeName == name || manifests.HasExactNodePin(&d.Spec.Template.Spec, name) {
		return false
	}
	// A legacy hostname selector can also reach a differently named Node.
	// Do not infer that a label change already terminated any bound Pod.
	return podMayUseNode(&d.Spec.Template.Spec, node, "") &&
		d.Spec.Template.Spec.NodeSelector[corev1.LabelHostname] == node.Labels[corev1.LabelHostname] &&
		node.Labels[corev1.LabelHostname] != ""
}

type deploymentClaimKey struct {
	name string
	uid  types.UID
}

type boundPodOccupancy struct {
	occupied, running bool
}

type deploymentProducerClaims struct {
	bound   map[string]boundPodOccupancy
	pending []*corev1.PodSpec
}

// Placement constraints can restrict an unbound producer, but cannot vacate
// a bound Pod. Do not use template labels as placement or ownership evidence.
func producerMayReachNode(pod *corev1.PodSpec, node *corev1.Node) bool {
	if pod.NodeName != "" {
		return pod.NodeName == node.Name
	}
	return podMayUseNode(pod, node, "") && labels.SelectorFromSet(pod.NodeSelector).Matches(labels.Set(node.Labels))
}

// Index verified child producers independently of the current Deployment
// template. The caller checks that the Deployment belongs to the Yanet.
func listDeploymentProducerClaims(ctx context.Context, reader client.Reader, namespace string) (map[deploymentClaimKey]*deploymentProducerClaims, error) {
	sets := &appsv1.ReplicaSetList{}
	if err := reader.List(ctx, sets, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list replica sets for node exclusivity in %q: %w", namespace, err)
	}
	type setOwner struct {
		uid    types.UID
		claims *deploymentProducerClaims
	}
	byName := make(map[string]setOwner, len(sets.Items))
	claims := make(map[deploymentClaimKey]*deploymentProducerClaims)
	for i := range sets.Items {
		set := &sets.Items[i]
		owner := metav1.GetControllerOfNoCopy(set)
		if set.Namespace != namespace || set.UID == "" || owner == nil || owner.APIVersion != appsv1.SchemeGroupVersion.String() || owner.Kind != "Deployment" || owner.UID == "" {
			continue
		}
		key := deploymentClaimKey{name: owner.Name, uid: owner.UID}
		if claims[key] == nil {
			claims[key] = &deploymentProducerClaims{bound: make(map[string]boundPodOccupancy)}
		}
		byName[set.Name] = setOwner{uid: set.UID, claims: claims[key]}
		if replicaSetMayProduce(set) {
			claims[key].pending = append(claims[key].pending, &set.Spec.Template.Spec)
		}
	}
	if len(byName) == 0 {
		return claims, nil
	}
	// Read Pods after producer state so a scale-down observed here does not
	// hide a Pod created before the scale-down. These lists are not atomic.
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list pods for node exclusivity in %q: %w", namespace, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		if pod.Namespace != namespace || owner == nil || owner.APIVersion != appsv1.SchemeGroupVersion.String() || owner.Kind != "ReplicaSet" || owner.UID == "" {
			continue
		}
		set, found := byName[owner.Name]
		if !found || set.uid != owner.UID {
			continue
		}
		terminal := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		node := pod.Spec.NodeName
		if node == "" {
			if !terminal {
				set.claims.pending = append(set.claims.pending, &pod.Spec)
			}
		} else if !terminal || !pod.DeletionTimestamp.IsZero() {
			set.claims.bound[node] = boundPodOccupancy{occupied: true, running: pod.DeletionTimestamp.IsZero() || set.claims.bound[node].running}
		}
	}
	return claims, nil
}

// validateExclusiveNodes enforces the host-resource invariant that one node
// belongs to at most one Yanet. Services may be shared by box type, but two
// installations cannot safely share DPDK devices, hugepages, or BIRD sockets.
type nodeSelectionConflict struct {
	messages         []string
	cleanupNodeNames map[string]struct{}
	cleanupProducers map[client.ObjectKey]metav1.Preconditions
}

func (e *nodeSelectionConflict) Error() string {
	return strings.Join(e.messages, "; ")
}

func (r *YanetReconciler) validateExclusiveNodes(
	ctx context.Context,
	yanet *yanetv1alpha1.Yanet,
	nodes []corev1.Node,
) error {
	if len(nodes) == 0 {
		return nil
	}
	installations := &yanetv1alpha1.YanetList{}
	if err := r.liveReader().List(ctx, installations); err != nil {
		return fmt.Errorf("list Yanet objects for node exclusivity: %w", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.liveReader().List(ctx, deployments); err != nil {
		return fmt.Errorf("list Deployments for node exclusivity: %w", err)
	}
	// Old ReplicaSets and pending Pods can outlive the current template.
	// Read one inventory per namespace, only for verified installation workloads.
	producersByNamespace := make(map[string]map[deploymentClaimKey]*deploymentProducerClaims)
	type occupancy struct {
		templateClaim, bound, pending, draining bool
		legacyProducers                         []*appsv1.Deployment
	}
	workloadsOnNode := func(installation *yanetv1alpha1.Yanet, node *corev1.Node) (occupancy, error) {
		var result occupancy
		for deploymentIndex := range deployments.Items {
			deployment := &deployments.Items[deploymentIndex]
			if !controlledByYanet(deployment, installation) {
				continue
			}
			templateClaim := deploymentClaimsNode(deployment, node)
			logicalNode := deploymentClaimNode(deployment)
			result.templateClaim = result.templateClaim || templateClaim
			result.draining = result.draining || (templateClaim && !deployment.DeletionTimestamp.IsZero())
			// A live legacy template can reach this other Node before its first ReplicaSet exists.
			if templateClaim && logicalNode != "" && logicalNode != node.Name && !deploymentReplicasAreZero(deployment) {
				result.pending = true
			}
			if installation.UID == "" || deployment.UID == "" {
				continue
			}
			producers, loaded := producersByNamespace[deployment.Namespace]
			if !loaded {
				var err error
				producers, err = listDeploymentProducerClaims(ctx, r.liveReader(), deployment.Namespace)
				if err != nil {
					return result, err
				}
				producersByNamespace[deployment.Namespace] = producers
			}
			seen := producers[deploymentClaimKey{name: deployment.Name, uid: deployment.UID}]
			if seen == nil {
				continue
			}
			for _, pod := range seen.pending {
				if producerMayReachNode(pod, node) {
					result.pending = true
					break
				}
			}
			binding := seen.bound[node.Name]
			if !binding.occupied {
				continue
			}
			result.bound = true
			// Potential placement is a reason to wait, not to delete a workload
			// on a different Node. Only this verified binding authorizes cleanup.
			pod := &deployment.Spec.Template.Spec
			if (binding.running || templateClaim) &&
				deployment.DeletionTimestamp.IsZero() && !deploymentReplicasAreZero(deployment) &&
				logicalNode != "" && logicalNode != node.Name && pod.NodeName == "" &&
				pod.NodeSelector[corev1.LabelHostname] == logicalNode && !manifests.HasExactNodePin(pod, logicalNode) {
				result.legacyProducers = append(result.legacyProducers, deployment)
			}
		}
		return result, nil
	}
	var conflicts []string
	cleanupNodes := make(map[string]struct{})
	cleanupProducers := make(map[client.ObjectKey]metav1.Preconditions)
	for i := range installations.Items {
		other := &installations.Items[i]
		if other.Namespace == yanet.Namespace && other.Name == yanet.Name {
			continue
		}
		for nodeIndex := range nodes {
			node := &nodes[nodeIndex]
			otherOccupancy, err := workloadsOnNode(other, node)
			if err != nil {
				return err
			}
			// A selector update does not terminate the existing Pods. The
			// incumbent retains its claim until its old workloads are removed.
			otherClaims := otherOccupancy.templateClaim || otherOccupancy.bound
			if !otherClaims && !otherOccupancy.pending && !labels.SelectorFromSet(other.Spec.NodeSelector).Matches(labels.Set(node.Labels)) {
				continue
			}
			currentOccupancy, err := workloadsOnNode(yanet, node)
			if err != nil {
				return err
			}
			currentClaims := currentOccupancy.templateClaim || currentOccupancy.bound
			currentWins := currentClaims && !otherClaims
			if currentClaims == otherClaims {
				currentWins = yanetPrecedes(yanet, other)
			}
			// Winning adjudication does not release the other owner's host
			// resources. Wait for verified Pods and relevant foreground deletion,
			// including when the competing template also matches directly.
			if currentWins && other.DeletionTimestamp.IsZero() && !otherOccupancy.bound && !otherOccupancy.pending && !otherOccupancy.draining {
				continue
			}
			conflicts = append(conflicts, fmt.Sprintf(
				"node %s is also selected by Yanet %s/%s",
				node.Name,
				other.Namespace,
				other.Name,
			))
			if currentClaims && !currentWins {
				cleanupNodes[node.Name] = struct{}{}
				for _, d := range currentOccupancy.legacyProducers {
					cleanupProducers[client.ObjectKeyFromObject(d)] = metav1.Preconditions{UID: &d.UID, ResourceVersion: &d.ResourceVersion}
				}
			}
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	// Acquisition conflicts must not block releasing former nodes, otherwise
	// two installations swapping selectors wait on one another forever. Keep
	// foreground deletion so an incumbent's claim survives until its Pods drain.
	selected := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		selected[node.Name] = struct{}{}
	}
	for i := range deployments.Items {
		deployment := &deployments.Items[i]
		if !controlledByYanet(deployment, yanet) {
			continue
		}
		name := deploymentClaimNode(deployment)
		if name != "" {
			if _, keep := selected[name]; !keep {
				cleanupNodes[name] = struct{}{}
			}
		}
	}
	sort.Strings(conflicts)
	return &nodeSelectionConflict{messages: conflicts, cleanupNodeNames: cleanupNodes, cleanupProducers: cleanupProducers}
}

func yanetPrecedes(left, right *yanetv1alpha1.Yanet) bool {
	leftCreated := left.CreationTimestamp.Time
	rightCreated := right.CreationTimestamp.Time
	if !leftCreated.Equal(rightCreated) {
		return leftCreated.Before(rightCreated)
	}
	leftKey := left.Namespace + "/" + left.Name
	rightKey := right.Namespace + "/" + right.Name
	return leftKey < rightKey
}

// applyInlineConfigMaps creates/updates ConfigMaps for the inline
// configuration of the resolved component. ConfigMap names are stable
// (hash of content + deployment identity) so a content change yields
// a fresh ConfigMap and a Pod rollout.
//
// Returns the slice of ConfigMap names that should belong to the
// desired set so the prune helper does not delete them, and whether a
// read-only observation found configuration drift for the component.
func (r *YanetReconciler) applyInlineConfigMaps(
	ctx context.Context,
	yanet *yanetv1alpha1.Yanet,
	buildCtx manifests.BuildContext,
	rc *helpers.ResolvedComponent,
	autoSync bool,
) (names []string, drift bool, resultErr error) {
	cmaps := manifests.InlineConfigMaps(buildCtx, rc)
	if len(cmaps) == 0 {
		return nil, false, nil
	}
	names = make([]string, 0, len(cmaps))
	for name, content := range cmaps {
		names = append(names, name)
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: buildCtx.Namespace,
				Labels: map[string]string{
					manifests.LabelYanet:     buildCtx.YanetName,
					manifests.LabelComponent: rc.Name,
				},
			},
			Data: map[string]string{"config": content},
		}
		if !autoSync {
			// Even with autoSync off, ConfigMaps must exist for
			// the Pod to mount them; track desired names but do
			// not create when the user explicitly opted out.
			existing := &corev1.ConfigMap{}
			err := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: buildCtx.Namespace}, existing)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, false, fmt.Errorf("configmap get %s/%s: %w", buildCtx.Namespace, name, err)
			}
			if apierrors.IsNotFound(err) || !controlledByYanet(existing, yanet) ||
				!existing.DeletionTimestamp.IsZero() || !apiequality.Semantic.DeepEqual(existing.Data, cm.Data) {
				drift = true
			}
			continue
		}
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
			if cm.ResourceVersion != "" && !controlledByYanet(cm, yanet) {
				return fmt.Errorf("ConfigMap %s/%s already exists without the desired controller owner", cm.Namespace, cm.Name)
			}
			cm.Data = map[string]string{"config": content}
			ensureLabel(&cm.ObjectMeta, manifests.LabelYanet, buildCtx.YanetName)
			ensureLabel(&cm.ObjectMeta, manifests.LabelComponent, rc.Name)
			// R8: install the proper controller OwnerReference
			// using the runtime Scheme. This guarantees the
			// APIVersion/Kind are filled correctly even when
			// the input Yanet's TypeMeta is empty (which it is
			// after a typed Get).
			if r.Scheme != nil {
				if serr := controllerutil.SetControllerReference(yanet, cm, r.Scheme); serr != nil {
					return serr
				}
			}
			return r.checkGlobalStop()
		})
		if err != nil {
			return nil, false, fmt.Errorf("configmap %s/%s: %w", buildCtx.Namespace, name, err)
		}
	}
	return names, drift, nil
}

// applyDeployment creates/updates a Deployment when AutoSync is on.
// When AutoSync is off, only reports the diff state for Status.
//
// Returns the sync state, an optional throttle duration, and any Kubernetes API
// error. Unchanged Deployments are not written and do not consume the global
// UpdateWindow.
func (r *YanetReconciler) applyDeployment(
	ctx context.Context,
	desired *appsv1.Deployment,
	autoSync bool,
	updateWindow time.Duration,
	nodeName string,
	logger logr.Logger,
) (string, time.Duration, error) {
	existing := &appsv1.Deployment{}
	key := types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}
	getErr := r.Client.Get(ctx, key, existing)

	if apierrors.IsNotFound(getErr) {
		if !autoSync {
			return "out-of-sync (missing)", 0, nil
		}
		mergeManagedMeta(&desired.ObjectMeta, desired.ObjectMeta.DeepCopy())
		if err := r.checkGlobalStop(); err != nil {
			return "sync-waiting", 0, err
		}
		if err := r.Client.Create(ctx, desired); err != nil {
			logger.Error(err, "Create failed", "deployment", desired.Name)
			return "error", 0, fmt.Errorf("create Deployment %s/%s: %w", desired.Namespace, desired.Name, err)
		}
		yanetDeploymentsCreatedTotal.WithLabelValues(desired.Name, desired.Namespace).Inc()
		return "synced", 0, nil
	}
	if getErr != nil {
		logger.Error(getErr, "Get failed", "deployment", desired.Name)
		return "error", 0, fmt.Errorf("get Deployment %s/%s: %w", desired.Namespace, desired.Name, getErr)
	}
	if err := validateDeploymentOwnership(existing, desired); err != nil {
		return "error", 0, err
	}
	if deploymentReplicasAreZero(desired) && len(manifests.OnlinePolicyTargets(existing)) > 0 {
		// A drain must retain the live authorization mount, even if the
		// configuration no longer declares certificates.
		state, err := r.drainCredentialWorkload(ctx, desired, autoSync)
		return state, 0, err
	}

	// R10: handle 409 Conflict by re-fetching and re-applying the
	// desired spec. Without this, two operator replicas (now that
	// leader-election is on by default replicaCount may still be
	// >1) would race each other to the loser's exit code.
	updated := false
	state := "synced"
	var requeue time.Duration
	updErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh := &appsv1.Deployment{}
		if gerr := r.Client.Get(ctx, key, fresh); gerr != nil {
			return gerr
		}
		if ownershipErr := validateDeploymentOwnership(fresh, desired); ownershipErr != nil {
			return ownershipErr
		}
		candidate, changed, err := r.desiredDeploymentUpdate(ctx, fresh, desired)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if !autoSync {
			state = "out-of-sync"
			return nil
		}
		// Only real drift consumes the update window, not API defaults.
		if requeue = r.checkUpdateRequeue(logger, updateWindow, nodeName); requeue > 0 {
			yanetUpdateThrottledTotal.WithLabelValues(desired.Name, desired.Namespace).Inc()
			state = "sync-waiting"
			return nil
		}
		if err := r.checkGlobalStop(); err != nil {
			return err
		}
		if err := r.Client.Update(ctx, candidate); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if updErr != nil {
		if !apierrors.IsConflict(updErr) {
			logger.Error(updErr, "Update failed", "deployment", desired.Name)
		}
		return "error", 0, fmt.Errorf("update Deployment %s/%s: %w", desired.Namespace, desired.Name, updErr)
	}
	if updated {
		yanetDeploymentsUpdatedTotal.WithLabelValues(desired.Name, desired.Namespace).Inc()
	}
	return state, requeue, nil
}

func (r *YanetReconciler) desiredDeploymentUpdate(
	ctx context.Context,
	existing, desired *appsv1.Deployment,
) (*appsv1.Deployment, bool, error) {
	candidate := existing.DeepCopy()
	candidate.Spec = *desired.Spec.DeepCopy()
	candidate.OwnerReferences = append([]metav1.OwnerReference(nil), desired.OwnerReferences...)
	// Keep foreign metadata while removing keys previously managed by the
	// operator that disappeared from the desired object.
	mergeManagedMeta(&candidate.ObjectMeta, &desired.ObjectMeta)
	if !deploymentUpdateChanged(existing, candidate) {
		return candidate, false, nil
	}
	if err := r.checkGlobalStop(); err != nil {
		return nil, false, err
	}
	// client-go's scheme does not install API-server defaults. Normalize via
	// admission on apparent drift, even in report-only mode, without persisting.
	// Reuse this exact candidate for the write; rebuilding it would lose defaults
	// and could turn removed patch fields into perpetual drift.
	if err := r.Client.Update(ctx, candidate, client.DryRunAll); err != nil {
		return nil, false, fmt.Errorf("normalize Deployment %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	return candidate, deploymentUpdateChanged(existing, candidate), nil
}

func deploymentUpdateChanged(existing, candidate *appsv1.Deployment) bool {
	return !apiequality.Semantic.DeepEqual(existing.Spec, candidate.Spec) ||
		!apiequality.Semantic.DeepEqual(existing.OwnerReferences, candidate.OwnerReferences) ||
		!apiequality.Semantic.DeepEqual(existing.Labels, candidate.Labels) ||
		!apiequality.Semantic.DeepEqual(existing.Annotations, candidate.Annotations)
}

func validateDeploymentOwnership(existing, desired *appsv1.Deployment) error {
	desiredOwner := metav1.GetControllerOf(desired)
	if desiredOwner == nil {
		return fmt.Errorf("desired Deployment %s/%s has no controller owner", desired.Namespace, desired.Name)
	}
	existingOwner := metav1.GetControllerOf(existing)
	if existingOwner == nil {
		return fmt.Errorf("existing Deployment %s/%s has no desired controller owner", existing.Namespace, existing.Name)
	}
	if desiredOwner.UID != "" && existingOwner.UID != desiredOwner.UID {
		return fmt.Errorf("existing Deployment %s/%s is controlled by another resource instance", existing.Namespace, existing.Name)
	}
	if existingOwner.APIVersion != desiredOwner.APIVersion ||
		existingOwner.Kind != desiredOwner.Kind || existingOwner.Name != desiredOwner.Name {
		return fmt.Errorf("existing Deployment %s/%s is controlled by another resource", existing.Namespace, existing.Name)
	}
	return nil
}

func validateServiceOwnership(existing, desired *corev1.Service) error {
	desiredOwner := metav1.GetControllerOf(desired)
	if desiredOwner == nil {
		return fmt.Errorf("desired Service %s/%s has no controller owner", desired.Namespace, desired.Name)
	}
	existingOwner := metav1.GetControllerOf(existing)
	if existingOwner == nil {
		return fmt.Errorf("existing Service %s/%s has no desired controller owner", existing.Namespace, existing.Name)
	}
	if desiredOwner.UID != "" && existingOwner.UID != desiredOwner.UID {
		return fmt.Errorf("existing Service %s/%s is controlled by another resource instance", existing.Namespace, existing.Name)
	}
	if existingOwner.APIVersion != desiredOwner.APIVersion ||
		existingOwner.Kind != desiredOwner.Kind || existingOwner.Name != desiredOwner.Name {
		return fmt.Errorf("existing Service %s/%s is controlled by another resource", existing.Namespace, existing.Name)
	}
	return nil
}

// aggregateSyncStatus buckets per-node deployment statuses into the
// CR-level Status.Sync slice form.
func aggregateSyncStatus(byNode map[string]yanetv1alpha1.NodeStatus) yanetv1alpha1.SyncStatus {
	var out yanetv1alpha1.SyncStatus
	for _, ns := range byNode {
		for name, state := range ns.Deployments {
			switch state {
			case "synced":
				out.Synced = append(out.Synced, name)
			case "sync-waiting", syncWaitingCredentials:
				out.SyncWaiting = append(out.SyncWaiting, name)
			case "error":
				out.Error = append(out.Error, name)
			default:
				out.OutOfSync = append(out.OutOfSync, name)
			}
		}
	}
	sort.Strings(out.Synced)
	sort.Strings(out.SyncWaiting)
	sort.Strings(out.OutOfSync)
	sort.Strings(out.Error)
	return out
}

// mergeManagedKV merges desired into existing:
//   - keys in prevManaged but absent from desired: removed.
//   - keys in desired: written (overwrite or add).
//   - other keys in existing: kept (foreign — sidecars, webhooks).
//
// prevManaged is the key set the operator owned on the previous
// reconcile. When empty (first reconcile or pre-tracking resource),
// no key is removed — equivalent to a plain soft merge.
func mergeManagedKV(existing, desired map[string]string, prevManaged []string) map[string]string {
	if len(existing) == 0 && len(desired) == 0 {
		return nil
	}
	out := make(map[string]string, len(existing)+len(desired))
	for k, v := range existing {
		out[k] = v
	}
	for _, k := range prevManaged {
		if _, want := desired[k]; !want {
			delete(out, k)
		}
	}
	for k, v := range desired {
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeManagedMeta updates fresh's labels and annotations from desired,
// preserving foreign keys and removing operator-owned keys that have
// been retracted (e.g. a label dropped from a patch). The previously
// owned key sets are read from fresh's tracking annotations and
// rewritten afterwards to reflect the current desired sets.
func mergeManagedMeta(fresh, desired *metav1.ObjectMeta) {
	prevLabels := parseManagedKeys(fresh.Annotations[manifests.AnnotationManagedLabels])
	prevAnnos := parseManagedKeys(fresh.Annotations[manifests.AnnotationManagedAnnotations])

	fresh.Labels = mergeManagedKV(fresh.Labels, desired.Labels, prevLabels)
	fresh.Annotations = mergeManagedKV(fresh.Annotations, desired.Annotations, prevAnnos)

	if len(desired.Labels) > 0 {
		if fresh.Annotations == nil {
			fresh.Annotations = make(map[string]string, 2)
		}
		fresh.Annotations[manifests.AnnotationManagedLabels] = serializeManagedKeys(desired.Labels)
	} else if fresh.Annotations != nil {
		delete(fresh.Annotations, manifests.AnnotationManagedLabels)
	}
	if len(desired.Annotations) > 0 {
		if fresh.Annotations == nil {
			fresh.Annotations = make(map[string]string, 2)
		}
		fresh.Annotations[manifests.AnnotationManagedAnnotations] = serializeManagedKeys(desired.Annotations)
	} else if fresh.Annotations != nil {
		delete(fresh.Annotations, manifests.AnnotationManagedAnnotations)
	}
	if len(fresh.Annotations) == 0 {
		fresh.Annotations = nil
	}
}

func parseManagedKeys(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// serializeManagedKeys returns a sorted, comma-separated key list.
// Sorting keeps the tracking annotation deterministic across
// reconciles and avoids spurious Update calls.
func serializeManagedKeys(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// ensureLabel sets a non-empty label on the given metadata, creating
// the labels map when nil. Empty values are silently ignored to avoid
// dropping label keys that downstream consumers rely on.
func ensureLabel(meta *metav1.ObjectMeta, key, value string) {
	if value == "" {
		return
	}
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[key] = value
}
