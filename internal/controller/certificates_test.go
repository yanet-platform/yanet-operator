package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"reflect"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/configsnapshot"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func certificateEnvironment(t *testing.T) (*YanetReconciler, *api.Yanet, *corev1.Node) {
	t.Helper()
	yanet := &api.Yanet{ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "default", UID: "installation-uid", Generation: 1, Finalizers: []string{yanetFinalizer}}, Spec: api.YanetSpec{BoxType: "release", AutoSync: helpers.PtrTrue()}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker.example.test", UID: "node-uid"}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"hugepages-2Mi": resource.MustParse("1Gi")}}}
	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(yanet, node).WithStatusSubresource(&api.Yanet{}, &appsv1.Deployment{}, newCertificate()).Build()
	cfg := minimalConfig()
	cfg.Certificates = &api.CertificateManagementSpec{IssuerRef: api.CertificateIssuerRef{Name: "issuer", Kind: "Issuer"}, TrustDomain: "example.test", TrustBundle: corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "trust"}, Key: "ca.crt"}, HostPath: "/var/lib/yanet/pki", ExporterImage: "example.test/operator@sha256:" + strings.Repeat("a", 64), Duration: "87600h", RenewBefore: "480h", Profiles: []api.CertificateProfile{{Name: "gateway", Component: "controlplane", Container: "controlplane", MountPath: "/etc/yanet2/pki/gateway", Usage: "server", DNSNames: []string{"{node}"}}}}
	if err := cl.Create(context.Background(), &api.YanetConfig{ObjectMeta: metav1.ObjectMeta{Name: api.YanetConfigName, UID: "config-uid", Generation: 1}, Spec: *cfg.DeepCopy()}); err != nil {
		t.Fatal(err)
	}
	store := &configsnapshot.Store{}
	store.Set(cfg)
	return &YanetReconciler{Client: cl, GlobalConfig: store, ManageCertificates: true}, yanet, node
}

// Publish a configuration change at the API boundary. Fake clients do not bump generation.
func publishCertificateConfig(t *testing.T, r *YanetReconciler, spec api.YanetConfigSpec) {
	t.Helper()
	cfg := &api.YanetConfig{}
	if err := r.Get(context.Background(), client.ObjectKey{Name: api.YanetConfigName}, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Spec = spec
	cfg.Generation++
	if err := r.Update(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

func reconcileCertificates(t *testing.T, r *YanetReconciler, yanet *api.Yanet) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}); err != nil {
		t.Fatal(err)
	}
}

func listCertificates(t *testing.T, r *YanetReconciler) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(manifests.CertificateGVK.GroupVersion().WithKind("CertificateList"))
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestManagedCertificatesWaitForIssuanceAndDelivery(t *testing.T) {
	r, yanet, _ := certificateEnvironment(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(yanet)}
	reconcileCertificates(t, r, yanet)
	certificates := listCertificates(t, r)
	if len(certificates) != 1 {
		t.Fatalf("expected one stable role certificate, got %d", len(certificates))
	}
	certificate := certificates[0].DeepCopy()
	version := certificate.GetResourceVersion()
	reconcileCertificates(t, r, yanet)
	if got := listCertificates(t, r)[0].GetResourceVersion(); got != version {
		t.Fatalf("reconcile rewrote the certificate: %s -> %s", version, got)
	}
	// A typed cert-manager webhook may canonicalize durations and omit false.
	certificate.Object["spec"].(map[string]any)["duration"] = "87600h0m0s"
	certificate.Object["spec"].(map[string]any)["renewBefore"] = "480h0m0s"
	delete(certificate.Object["spec"].(map[string]any), "isCA")
	if err := r.Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
	version = certificate.GetResourceVersion()
	reconcileCertificates(t, r, yanet)
	if got := listCertificates(t, r)[0].GetResourceVersion(); got != version {
		t.Fatal("cert-manager defaulting caused an issuance loop")
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), deployments); err != nil {
		t.Fatal(err)
	}
	var delivery *appsv1.Deployment
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if d.Labels[manifests.LabelComponent] == "controlplane" {
			t.Fatal("consumer started before issuance and delivery")
		}
		if d.Labels[manifests.LabelComponent] == "credential-delivery" {
			delivery = d.DeepCopy()
		}
	}
	if delivery != nil {
		t.Fatal("delivery started before desired issuance")
	}
	// Issuance alone must not unblock the consumer.
	certificate.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": certificate.GetGeneration()}}}
	if err := r.Status().Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, yanet)
	delivery = certificateWorkload(t, r, "credential-delivery")
	if err := r.List(context.Background(), deployments, client.MatchingLabels{manifests.LabelComponent: "controlplane"}); err != nil || len(deployments.Items) != 0 {
		t.Fatalf("Secret readiness unblocked consumers: %+v %v", deployments.Items, err)
	}
	if err := r.Get(context.Background(), request.NamespacedName, yanet); err != nil {
		t.Fatal(err)
	}
	if !apimeta.IsStatusConditionTrue(yanet.Status.Conditions, "CertificatesIssued") || !apimeta.IsStatusConditionFalse(yanet.Status.Conditions, "CredentialsDelivered") {
		t.Fatalf("issued and delivered status were conflated: %+v", yanet.Status.Conditions)
	}
	delivery.Status = appsv1.DeploymentStatus{ObservedGeneration: delivery.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := r.Status().Update(context.Background(), delivery); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, yanet)
	if err := r.List(context.Background(), deployments, client.MatchingLabels{manifests.LabelComponent: "controlplane"}); err != nil || len(deployments.Items) != 1 {
		t.Fatalf("delivered credentials did not unblock consumer: %+v %v", deployments.Items, err)
	}
	if !manifests.RequiresCertificateDelivery(&deployments.Items[0]) {
		t.Fatal("consumer has no persistent credential mount")
	}
	consumer := &deployments.Items[0]
	if !manifests.OnlinePolicyTargets(consumer)["controlplane"] {
		t.Fatal("applied gateway cannot load policy from its read-only local mount")
	}
	consumerVersion := deployments.Items[0].ResourceVersion
	// A pending renewal keeps the existing working consumer, including its version.
	certificate = listCertificates(t, r)[0].DeepCopy()
	certificate.Object["status"] = map[string]any{}
	if err := r.Status().Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, yanet)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&deployments.Items[0]), &deployments.Items[0]); err != nil {
		t.Fatal(err)
	}
	if deployments.Items[0].ResourceVersion != consumerVersion {
		t.Fatal("pending issuance restarted a working consumer")
	}
	// Explicit drain cannot be held hostage by the unavailable issuer/exporter.
	if err := r.Get(context.Background(), request.NamespacedName, yanet); err != nil {
		t.Fatal(err)
	}
	yanet.Spec.Enabled = helpers.PtrFalse()
	if err := r.Update(context.Background(), yanet); err != nil {
		t.Fatal(err)
	}
	certificate = listCertificates(t, r)[0].DeepCopy()
	certificate.SetOwnerReferences(nil)
	if err := r.Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), request); err == nil {
		t.Fatal("foreign certificate must still be reported during drain")
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(&deployments.Items[0]), &deployments.Items[0]); err != nil {
		t.Fatal(err)
	}
	if *deployments.Items[0].Spec.Replicas != 0 {
		t.Fatal("credential wait blocked explicit drain")
	}
}

func TestManagedCertificatesReportOnlyStopAndOwnership(t *testing.T) {
	for _, mode := range []string{"report-only", "stop", "feature-disabled"} {
		t.Run(mode, func(t *testing.T) {
			r, y, _ := certificateEnvironment(t)
			switch mode {
			case "report-only":
				y.Spec.AutoSync = helpers.PtrFalse()
				if err := r.Update(context.Background(), y); err != nil {
					t.Fatal(err)
				}
			case "stop":
				cfg, _ := r.GlobalConfig.Get()
				cfg.Stop = true
				publishCertificateConfig(t, r, cfg)
			case "feature-disabled":
				r.ManageCertificates = false
			}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
			if mode == "feature-disabled" && err == nil {
				t.Fatal("missing manager opt-in was silently accepted")
			}
			if mode != "feature-disabled" && err != nil {
				t.Fatal(err)
			}
			if len(listCertificates(t, r)) != 0 {
				t.Fatal("read-only reconcile issued credentials")
			}
		})
	}
	r, y, _ := certificateEnvironment(t)
	reconcileCertificates(t, r, y)
	certificate := listCertificates(t, r)[0].DeepCopy()
	certificate.SetOwnerReferences(nil)
	if err := r.Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), deployments, client.MatchingLabels{manifests.LabelComponent: "credential-delivery"}); err != nil {
		t.Fatal(err)
	}
	for i := range deployments.Items {
		if err := r.Delete(context.Background(), &deployments.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)}); err == nil {
		t.Fatal("foreign certificate was adopted")
	}
	if err := r.List(context.Background(), deployments, client.MatchingLabels{manifests.LabelComponent: "credential-delivery"}); err != nil || len(deployments.Items) != 0 {
		t.Fatalf("foreign Secret was mounted: %v %v", deployments.Items, err)
	}
}

func TestManagedCertificatesNodeReleaseCleansIssuance(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	reconcileCertificates(t, r, y)
	certificate := listCertificates(t, r)[0].DeepCopy()
	if err := r.Delete(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, y)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(certificate), newCertificate()); !apierrors.IsNotFound(err) {
		t.Fatalf("released node kept issuing new credentials: %v", err)
	}
}

func TestManagedCertificatesWaitingReason(t *testing.T) {
	r, y, _ := certificateEnvironment(t)
	reconcileCertificates(t, r, y)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(y), y); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(y.Status.Conditions, "Progressing")
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "WaitingForCredentials" {
		t.Fatalf("credential prerequisites must not report an update-window delay: %+v", condition)
	}
	if apimeta.IsStatusConditionTrue(y.Status.Conditions, "Ready") {
		t.Fatal("pending credentials reported a ready installation")
	}
}

func TestManagedCertificatesDeploymentConflicts(t *testing.T) {
	for _, mixedFailure := range []bool{false, true} {
		name := "conflict-only"
		if mixedFailure {
			name = "conflict-and-forbidden"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, y, _ := certificateEnvironment(t)
			reconcileCertificates(t, r, y)
			markCertificatesIssued(t, r)
			reconcileCertificates(t, r, y)
			list := &appsv1.DeploymentList{}
			if err := r.List(ctx, list, client.MatchingLabels{manifests.LabelComponent: "credential-delivery"}); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 {
				t.Fatalf("expected delivery deployment, got %d", len(list.Items))
			}
			delivery := list.Items[0].DeepCopy()
			two := int32(2)
			delivery.Spec.Replicas = &two
			if err := r.Update(ctx, delivery); err != nil {
				t.Fatal(err)
			}
			inject := true
			conflicts := 0
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					options := &client.UpdateOptions{}
					for _, option := range opts {
						option.ApplyToUpdate(options)
					}
					if inject && len(options.DryRun) > 0 {
						if _, ok := obj.(*appsv1.Deployment); ok {
							conflicts++
							return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, obj.GetName(), errors.New("resource version changed"))
						}
					}
					return cl.Update(ctx, obj, opts...)
				},
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if inject && mixedFailure {
						if _, ok := list.(*corev1.PodList); ok {
							return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("access denied"))
						}
					}
					return cl.List(ctx, list, opts...)
				},
			})
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
			if conflicts == 0 {
				t.Fatal("test did not exercise a deployment dry-run conflict")
			}
			if mixedFailure {
				if err == nil || !strings.Contains(err.Error(), "access denied") {
					t.Fatalf("a concurrent conflict hid the real API failure: %v", err)
				}
				return
			}
			if err != nil || result.RequeueAfter <= 0 {
				t.Fatalf("expected a quiet scheduled retry, got %+v, %v", result, err)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(y), y); err != nil {
				t.Fatal(err)
			}
			if apimeta.IsStatusConditionTrue(y.Status.Conditions, "Degraded") {
				t.Fatalf("ordinary resource-version contention degraded the installation: %+v", y.Status.Conditions)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(delivery), delivery); err != nil {
				t.Fatal(err)
			}
			if *delivery.Spec.Replicas != 2 {
				t.Fatal("conflicting dry-run persisted a deployment change")
			}
			inject = false
			reconcileCertificates(t, r, y)
			if err := r.Get(ctx, client.ObjectKeyFromObject(delivery), delivery); err != nil {
				t.Fatal(err)
			}
			if *delivery.Spec.Replicas != 1 {
				t.Fatal("reconcile did not recover after contention ended")
			}
		})
	}
}

func markCertificatesIssued(t *testing.T, r *YanetReconciler) {
	t.Helper()
	for _, c := range listCertificates(t, r) {
		c.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": c.GetGeneration()}}}
		if err := r.Status().Update(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
	}
}

func readyCertificateDeployments(t *testing.T, r *YanetReconciler) {
	t.Helper()
	list := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		d := &list.Items[i]
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas, AvailableReplicas: replicas}
		if err := r.Status().Update(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
}

func certificateWorkload(t *testing.T, r *YanetReconciler, component string) *appsv1.Deployment {
	t.Helper()
	list := &appsv1.DeploymentList{}
	if err := r.List(context.Background(), list, client.MatchingLabels{manifests.LabelComponent: component}); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected one %s workload, got %d", component, len(list.Items))
	}
	return list.Items[0].DeepCopy()
}

func startCertificateWorkloads(t *testing.T, r *YanetReconciler, y *api.Yanet) {
	t.Helper()
	reconcileCertificates(t, r, y)
	markCertificatesIssued(t, r)
	reconcileCertificates(t, r, y)
	d := certificateWorkload(t, r, "credential-delivery")
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := r.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, y)
	consumer := certificateWorkload(t, r, "controlplane")
	consumer.Status = appsv1.DeploymentStatus{ObservedGeneration: consumer.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := r.Status().Update(context.Background(), consumer); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(y), y); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, y)
}

func TestManagedCertificatesDrainDespiteCertificateFailure(t *testing.T) {
	for _, mode := range []string{"forbidden", "foreign-certificate", "foreign-delivery", "missing-delivery", "stop", "report-only", "healthy-certificates"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			r, y, _ := certificateEnvironment(t)
			startCertificateWorkloads(t, r, y)
			d := certificateWorkload(t, r, "credential-delivery")
			if mode == "foreign-delivery" {
				d.OwnerReferences = nil
				if err := r.Update(ctx, d); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "missing-delivery" {
				if err := r.Delete(ctx, d); err != nil {
					t.Fatal(err)
				}
			}
			before := d.DeepCopy()
			consumerBefore := certificateWorkload(t, r, "controlplane")
			if err := r.Get(ctx, client.ObjectKeyFromObject(y), y); err != nil {
				t.Fatal(err)
			}
			y.Spec.Enabled = helpers.PtrFalse()
			if mode == "report-only" {
				y.Spec.AutoSync = helpers.PtrFalse()
			}
			if err := r.Update(ctx, y); err != nil {
				t.Fatal(err)
			}
			if mode == "stop" {
				cfg, _ := r.GlobalConfig.Get()
				cfg.Stop = true
				publishCertificateConfig(t, r, cfg)
			}
			if mode == "foreign-certificate" {
				c := listCertificates(t, r)[0].DeepCopy()
				c.SetOwnerReferences(nil)
				if err := r.Update(ctx, c); err != nil {
					t.Fatal(err)
				}
			} else if mode != "healthy-certificates" {
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Certificate" {
						return apierrors.NewForbidden(schema.GroupResource{Group: "cert-manager.io", Resource: "certificates"}, key.Name, errors.New("issuance access denied"))
					}
					return cl.Get(ctx, key, obj, opts...)
				}})
			}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
			if (mode == "stop" || mode == "healthy-certificates") && err != nil {
				t.Fatal(err)
			}
			if mode != "stop" && mode != "healthy-certificates" && (err == nil || (mode != "foreign-certificate" && !strings.Contains(err.Error(), "issuance access denied"))) {
				t.Fatalf("lost certificate error: %v", err)
			}
			consumer := certificateWorkload(t, r, "controlplane")
			consumerReplicas := int32(0)
			if mode == "stop" || mode == "report-only" {
				consumerReplicas = 1
			}
			if *consumer.Spec.Replicas != consumerReplicas || !reflect.DeepEqual(consumer.Spec.Template, consumerBefore.Spec.Template) {
				t.Fatal("drain changed the consumer template or violated replica controls")
			}
			got := &appsv1.Deployment{}
			err = r.Get(ctx, client.ObjectKeyFromObject(d), got)
			if mode == "missing-delivery" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("created delivery during certificate failure: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := int32(0)
			if mode == "foreign-delivery" || mode == "stop" || mode == "report-only" {
				want = 1
			}
			if *got.Spec.Replicas != want {
				t.Fatalf("delivery replicas = %d, want %d", *got.Spec.Replicas, want)
			}
			before.Spec.Replicas = got.Spec.Replicas
			if !reflect.DeepEqual(before.Spec, got.Spec) || !reflect.DeepEqual(before.OwnerReferences, got.OwnerReferences) {
				t.Fatal("drain changed delivery sources/template/ownership")
			}
		})
	}
}

func TestManagedCertificatesFinalPodPreflightBeforeWrites(t *testing.T) {
	for _, tc := range []struct{ name, patch, want string }{
		{"mount-path", `{"spec":{"template":{"spec":{"containers":[{"name":"controlplane","volumeMounts":[{"name":"extra","mountPath":"/fixture"},{"name":"other","mountPath":"/fixture"},{"$patch":"replace"}]}],"volumes":[{"name":"extra","emptyDir":{}},{"name":"other","emptyDir":{}}]}}}}`, `duplicate volumeMount mountPath "/fixture"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, y, _ := certificateEnvironment(t)
			cfg, _ := r.GlobalConfig.Get()
			cfg.Patches = []api.NamedPatch{{Name: tc.name, Patch: runtime.RawExtension{Raw: []byte(tc.patch)}}}
			cfg.BoxTypes[0].Components.Controlplane.Patches = []string{tc.name}
			if _, err := (&api.YanetConfigCustomValidator{}).ValidateCreate(ctx, &api.YanetConfig{ObjectMeta: metav1.ObjectMeta{Name: api.YanetConfigName}, Spec: cfg}); err != nil {
				t.Fatalf("palette must pass admission before final composition: %v", err)
			}
			publishCertificateConfig(t, r, cfg)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected final Pod conflict containing %q: %v", tc.want, err)
			}
			if len(listCertificates(t, r)) != 0 {
				t.Fatal("preflight issued certificates before rejecting final consumer")
			}
			for _, list := range []client.ObjectList{&appsv1.DeploymentList{}, &corev1.ConfigMapList{}} {
				if err := r.List(ctx, list); err != nil {
					t.Fatal(err)
				}
				objects, err := apimeta.ExtractList(list)
				if err != nil {
					t.Fatal(err)
				}
				if len(objects) != 0 {
					t.Fatalf("preflight wrote %T before rejecting final consumer", list)
				}
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(y), y); err != nil {
				t.Fatal(err)
			}
		})
	}
}
