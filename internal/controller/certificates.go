package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newCertificate() *unstructured.Unstructured {
	c := &unstructured.Unstructured{}
	c.SetGroupVersionKind(manifests.CertificateGVK)
	return c
}

func (r *YanetReconciler) applyCertificates(ctx context.Context, yanet *api.Yanet, plan manifests.CertificatePlan, autoSync bool) (bool, error) {
	ready := true
	var errs []error
	for _, desired := range plan.Certificates {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			existing := newCertificate()
			err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
			if apierrors.IsNotFound(err) {
				ready = false
				if !autoSync {
					return nil
				}
				if stopErr := r.checkGlobalStop(ctx); stopErr != nil {
					return stopErr
				}
				return r.Create(ctx, desired.DeepCopy())
			}
			if err != nil {
				return err
			}
			if !controlledByYanet(existing, yanet) {
				return fmt.Errorf("certificate %s/%s has a different controller owner", existing.GetNamespace(), existing.GetName())
			}
			if !existing.GetDeletionTimestamp().IsZero() {
				ready = false
				return nil
			}
			existingSpec, normalizeErr := normalizedCertificateSpec(existing)
			if normalizeErr != nil {
				return normalizeErr
			}
			desiredSpec, normalizeErr := normalizedCertificateSpec(desired)
			if normalizeErr != nil {
				return normalizeErr
			}
			if !apiequality.Semantic.DeepEqual(existingSpec, desiredSpec) {
				ready = false
				if !autoSync {
					return nil
				}
				existing.Object["spec"] = desired.DeepCopy().Object["spec"]
				if stopErr := r.checkGlobalStop(ctx); stopErr != nil {
					return stopErr
				}
				return r.Update(ctx, existing)
			}
			conditions, _, err := unstructured.NestedSlice(existing.Object, "status", "conditions")
			if err != nil {
				return err
			}
			issued := false
			for _, value := range conditions {
				condition, ok := value.(map[string]any)
				if !ok {
					continue
				}
				observed, _, conditionErr := unstructured.NestedInt64(condition, "observedGeneration")
				if conditionErr != nil {
					return conditionErr
				}
				issued = issued || condition["type"] == "Ready" && condition["status"] == "True" && observed == existing.GetGeneration()
			}
			ready = ready && issued
			return nil
		})
		if err != nil {
			if errors.Is(err, errGlobalStop) || ctx.Err() != nil {
				return false, errors.Join(append(errs, err)...)
			}
			errs = append(errs, fmt.Errorf("reconcile Certificate %s: %w", desired.GetName(), err))
		}
	}
	return ready && len(errs) == 0, errors.Join(errs...)
}

func setCertificateConditionsUnknown(y *api.Yanet, enabled bool, reason, message string) {
	for _, name := range []string{"CertificatesIssued", "CredentialsDelivered"} {
		if !enabled {
			apimeta.RemoveStatusCondition(&y.Status.Conditions, name)
			continue
		}
		apimeta.SetStatusCondition(&y.Status.Conditions, metav1.Condition{
			Type: name, Status: metav1.ConditionUnknown, ObservedGeneration: y.Generation, Reason: reason, Message: message,
		})
	}
}

// cert-manager admission may serialize metav1.Duration canonically and omit
// zero-value isCA. Those representation changes must not retrigger issuance.
func normalizedCertificateSpec(certificate *unstructured.Unstructured) (map[string]any, error) {
	spec, _, err := unstructured.NestedMap(certificate.Object, "spec")
	if err != nil {
		return nil, err
	}
	if _, present := spec["isCA"]; !present {
		spec["isCA"] = false
	}
	for _, field := range []string{"duration", "renewBefore"} {
		if value, ok := spec[field].(string); ok {
			duration, parseErr := time.ParseDuration(value)
			if parseErr != nil {
				return nil, fmt.Errorf("certificate %s %s: %w", certificate.GetName(), field, parseErr)
			}
			spec[field] = duration.String()
		}
	}
	return spec, nil
}

// Select authorization profiles from box wiring, before workload enablement and
// replica patches affect which deployments and credentials run on a node.
func certificatesForWiredComponents(spec *api.CertificateManagementSpec, wired []helpers.ComponentRef) *api.CertificateManagementSpec {
	if spec == nil {
		return nil
	}
	components := make(map[string]bool, len(wired))
	for _, ref := range wired {
		name := ref.OperatorName
		if name == "" {
			name = string(ref.Kind)
		}
		components[name] = true
	}
	selected := *spec
	selected.Profiles = nil
	for _, profile := range spec.Profiles {
		if components[profile.Component] {
			selected.Profiles = append(selected.Profiles, profile)
		}
	}
	return &selected
}

func (r *YanetReconciler) certificateDeliveryReady(ctx context.Context, desired *appsv1.Deployment) (bool, error) {
	existing := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if err := validateDeploymentOwnership(existing, desired); err != nil {
		return false, err
	}
	_, changed, err := r.desiredDeploymentUpdate(ctx, existing, desired)
	if err != nil {
		return false, err
	}
	return !changed && existing.DeletionTimestamp.IsZero() && existing.Status.ObservedGeneration >= existing.Generation &&
		existing.Status.ReadyReplicas == 1 && existing.Status.UpdatedReplicas == 1 && existing.Status.Replicas == 1, nil
}

// A failed Certificate API must not prevent an explicit drain. Only change the
// replica count of an existing owned workload.
func (r *YanetReconciler) drainCredentialWorkload(ctx context.Context, desired *appsv1.Deployment, autoSync bool) (string, error) {
	state := "synced"
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing := &appsv1.Deployment{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if err := validateDeploymentOwnership(existing, desired); err != nil {
			return err
		}
		if existing.Spec.Replicas != nil && *existing.Spec.Replicas == 0 {
			return nil
		}
		if !autoSync {
			state = "out-of-sync (replicas)"
			return nil
		}
		zero := int32(0)
		existing.Spec.Replicas = &zero
		if err := r.checkGlobalStop(ctx); err != nil {
			return err
		}
		return r.Update(ctx, existing)
	})
	if err != nil {
		return "error", err
	}
	return state, nil
}

func setCertificateConditions(yanet *api.Yanet, enabled, issued, delivered bool) {
	for _, condition := range []struct {
		name             string
		ready            bool
		success, waiting string
	}{
		{"CertificatesIssued", issued, "Issued", "WaitingForIssuer"},
		{"CredentialsDelivered", delivered, "Delivered", "WaitingForDelivery"},
	} {
		if !enabled {
			apimeta.RemoveStatusCondition(&yanet.Status.Conditions, condition.name)
			continue
		}
		status, reason := metav1.ConditionFalse, condition.waiting
		if condition.ready {
			status, reason = metav1.ConditionTrue, condition.success
		}
		apimeta.SetStatusCondition(&yanet.Status.Conditions, metav1.Condition{Type: condition.name, Status: status, ObservedGeneration: yanet.Generation, Reason: reason, Message: "Issuance and durable delivery do not establish application credential loading"})
	}
}
