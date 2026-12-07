package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"time"

	api "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/credentials"
	"github.com/yanet-platform/yanet-operator/internal/helpers"
	"github.com/yanet-platform/yanet-operator/internal/manifests"
	"golang.org/x/crypto/ssh"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestOnlinePolicyWriterWaitsForOwnedProjection(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: y.Namespace, Name: manifests.PolicyConfigMapName(string(y.UID), string(node.UID)),
	}}
	if err := r.Create(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)}
	if _, err := r.Reconcile(t.Context(), req); err == nil || !strings.Contains(err.Error(), "not an active object owned") {
		t.Fatalf("expected projection ownership rejection, got %v", err)
	}
	writers := &appsv1.DeploymentList{}
	if err := r.List(t.Context(), writers, client.InNamespace(y.Namespace),
		client.MatchingLabels{manifests.LabelComponent: manifests.PolicyDeliveryComponent}); err != nil {
		t.Fatal(err)
	}
	if len(writers.Items) != 0 {
		t.Fatalf("started a writer mounting a ConfigMap whose ownership was rejected: %s", writers.Items[0].Name)
	}
}

func TestOnlinePolicyDisabledDrainPreservesConsumerTemplate(t *testing.T) {
	r, y, _ := certificateEnvironment(t)
	cfg, _ := r.GlobalConfig.Get()
	convergeOnlinePolicy(t, r, y)
	before := certificateWorkload(t, r, "controlplane")
	if len(manifests.OnlinePolicyTargets(before)) != 1 {
		t.Fatal("expected the running gateway to have a managed policy mount")
	}
	cfg.Certificates = nil
	publishCertificateConfig(t, r, cfg)
	y.Spec.Enabled = helpers.PtrFalse()
	y.Generation++
	if err := r.Update(t.Context(), y); err != nil {
		t.Fatal(err)
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)}
	_, drainErr := r.Reconcile(t.Context(), req)
	drained := certificateWorkload(t, r, "controlplane")
	if !deploymentReplicasAreZero(drained) {
		t.Fatalf("gateway was not drained: %v", drainErr)
	}
	if err := r.Get(t.Context(), req.NamespacedName, y); err != nil {
		t.Fatal(err)
	}
	y.Spec.Enabled = helpers.PtrTrue()
	y.Generation++
	if err := r.Update(t.Context(), y); err != nil {
		t.Fatal(err)
	}
	_, enableErr := r.Reconcile(t.Context(), req)
	after := certificateWorkload(t, r, "controlplane")
	if !reflect.DeepEqual(before.Spec.Template, drained.Spec.Template) ||
		(!deploymentReplicasAreZero(after) && len(manifests.OnlinePolicyTargets(after)) == 0) {
		t.Fatalf("drain stripped the gateway policy (targets after drain=%d, re-enabled replicas=%d targets=%d, enable error=%v)",
			len(manifests.OnlinePolicyTargets(drained)), *after.Spec.Replicas, len(manifests.OnlinePolicyTargets(after)), enableErr)
	}
}

func TestOnlinePolicyUnavailableSSHDoesNotBlockNodeRelease(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	node.Labels = map[string]string{"selected": "true"}
	if err := r.Update(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	y.Spec.NodeSelector = map[string]string{"selected": "true"}
	y.Generation++
	if err := r.Update(t.Context(), y); err != nil {
		t.Fatal(err)
	}
	sshTrust := createReviewSSHTrust(t, r, y)
	convergeOnlinePolicy(t, r, y)
	gw := certificateWorkload(t, r, "controlplane")
	if err := r.Delete(t.Context(), sshTrust); err != nil {
		t.Fatal(err)
	}
	node.Labels = nil
	if err := r.Update(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	_, reconcileErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
	got := &appsv1.Deployment{}
	err := r.Get(t.Context(), client.ObjectKeyFromObject(gw), got)
	if !apierrors.IsNotFound(err) && (err != nil || got.DeletionTimestamp.IsZero()) {
		t.Fatalf("no foreground cleanup of released gateway (reconcile=%v, get=%v)", reconcileErr, err)
	}
}

func createReviewSSHTrust(t *testing.T, r *YanetReconciler, y *api.Yanet) *corev1.ConfigMap {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ssh-trust", Namespace: y.Namespace},
		Data:       map[string]string{"ssh-ca.pub": string(ssh.MarshalAuthorizedKey(pub))},
	}
	if err := r.Create(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	cfg, _ := r.GlobalConfig.Get()
	cfg.Certificates.SSHTrustBundle = &corev1.ConfigMapKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: cm.Name}, Key: "ssh-ca.pub",
	}
	publishCertificateConfig(t, r, cfg)
	r.GlobalConfig.Set(cfg)
	return cm
}

func TestOnlinePolicyDeliveryNameReservedForSidecars(t *testing.T) {
	r, _, _ := certificateEnvironment(t)
	cfg, _ := r.GlobalConfig.Get()
	cfg.Patches = nil
	cfg.Components.Dataplane.Sidecars = []api.SidecarSpec{{Name: "policy-delivery", Image: api.ImageRef{Name: "demo", Tag: "v1"}}}
	cfg.BoxTypes[0].Components.Dataplane.Sidecars = map[string]api.BoxDataplaneSidecar{"policy-delivery": {}}
	validator := &api.YanetConfigCustomValidator{}
	_, err := validator.ValidateCreate(t.Context(), &api.YanetConfig{ObjectMeta: metav1.ObjectMeta{Name: api.YanetConfigName}, Spec: cfg})
	if err == nil || !strings.Contains(err.Error(), "policy-delivery") || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("expected reserved name rejection: %v", err)
	}
}

func TestOnlinePolicyCredentialMountCannotShadowPolicy(t *testing.T) {
	r, y, _ := certificateEnvironment(t)
	cfg, _ := r.GlobalConfig.Get()
	certs := cfg.Certificates
	certs.Profiles = append(certs.Profiles, api.CertificateProfile{
		Name: "client", Component: "controlplane", Container: "controlplane",
		MountPath: "/var/lib/yanet2/gateway-policy/current", Usage: "client",
	})
	for i := 0; i < 2; i++ {
		publishCertificateConfig(t, r, cfg)
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)}); err == nil ||
			!strings.Contains(err.Error(), "policy mount") {
			t.Errorf("profile order %q did not consistently reject policy mount overlap: %v", certs.Profiles[0].Name, err)
		}
		slices.Reverse(certs.Profiles)
	}
}

func TestOnlinePolicyExclusivityUsesLiveNodeLabels(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	y.Spec.NodeSelector = map[string]string{"rack": "selected"}
	y.Generation++
	if err := r.Update(t.Context(), y); err != nil {
		t.Fatal(err)
	}
	// With no incumbent producer, equal timestamps are ordered by name.
	older := &api.Yanet{ObjectMeta: metav1.ObjectMeta{
		Name: "aaa", Namespace: y.Namespace, UID: "other-uid", Generation: 1,
	}, Spec: api.YanetSpec{
		BoxType: y.Spec.BoxType, AutoSync: helpers.PtrTrue(), NodeSelector: map[string]string{"zone": "selected"},
	}}
	if err := r.Create(t.Context(), older); err != nil {
		t.Fatal(err)
	}
	node.Labels = map[string]string{"rack": "selected", "zone": "selected"}
	if err := r.Update(t.Context(), node); err != nil {
		t.Fatal(err)
	}
	stale := node.DeepCopy()
	delete(stale.Labels, "zone")
	base := r.Client.(client.WithWatch)
	r.APIReader = base
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if nodes, ok := list.(*corev1.NodeList); ok {
				nodes.Items = []corev1.Node{*stale.DeepCopy()}
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	_, reconcileErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
	deps := &appsv1.DeploymentList{}
	if err := base.List(t.Context(), deps); err != nil {
		t.Fatal(err)
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		if controlledByYanet(d, y) {
			t.Fatalf("stale labels let a losing installation acquire the live Node: deployment=%s err=%v", d.Name, reconcileErr)
		}
	}
}

func TestOnlinePolicyServerToggleKeepsExistingGatewaySpec(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	cfg, _ := r.GlobalConfig.Get()
	cfg.Components.Operators = []api.OperatorSpec{{Name: "peer", Containers: []api.OperatorContainer{
		{Name: "peer", Image: api.ImageRef{Name: "peer", Tag: "v1"}},
	}}}
	cfg.BoxTypes[0].Operators = map[string]api.BoxOperator{"peer": {}}
	cfg.Certificates.Profiles = append(cfg.Certificates.Profiles,
		api.CertificateProfile{Name: "peer-server", Component: "peer", Container: "peer",
			MountPath: "/etc/yanet2/pki/peer", Usage: "server", DNSNames: []string{"{node}"}},
		api.CertificateProfile{Name: "peer-client", Component: "peer", Container: "peer",
			MountPath: "/etc/yanet2/pki/peer-client", Usage: "client", GatewayPermissions: []string{"/example.v1.Service/Read"}},
	)
	publishCertificateConfig(t, r, cfg)
	convergeOnlinePolicy(t, r, y)
	before := certificateWorkload(t, r, "controlplane")
	writer := certificateWorkload(t, r, manifests.PolicyDeliveryComponent)
	beforeMap, _ := readPolicyConfigMap(t, r, y, node)
	for _, enabled := range []bool{false, true} {
		y.Spec.Components = &api.YanetComponentsOverride{Operators: map[string]api.YanetComponentOverride{
			"peer": {Enabled: &enabled},
		}}
		y.Generation++
		if err := r.Update(t.Context(), y); err != nil {
			t.Fatal(err)
		}
		reconcileCertificates(t, r, y)
		markCertificatesIssued(t, r)
		reconcileCertificates(t, r, y)
		readyCertificateDeployments(t, r)
		reconcileCertificates(t, r, y)
		peer := certificateWorkload(t, r, "peer")
		if deploymentReplicasAreZero(peer) == enabled {
			t.Fatalf("peer did not reach enabled=%t", enabled)
		}
		got := certificateWorkload(t, r, "controlplane")
		gotWriter := certificateWorkload(t, r, manifests.PolicyDeliveryComponent)
		cm, _ := readPolicyConfigMap(t, r, y, node)
		if !reflect.DeepEqual(got.Spec, before.Spec) || !reflect.DeepEqual(gotWriter.Spec, writer.Spec) ||
			!reflect.DeepEqual(cm.Data, beforeMap.Data) {
			t.Fatalf("toggle of separate dual-role component changed existing controlplane or policy")
		}
		if err := r.Get(t.Context(), client.ObjectKeyFromObject(y), y); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOnlinePolicyPauseKeepsProjection(t *testing.T) {
	for _, mode := range []string{"stop", "report-only", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			r, y, node := certificateEnvironment(t)
			cfg, _ := r.GlobalConfig.Get()
			convergeOnlinePolicy(t, r, y)
			projection, _ := readPolicyConfigMap(t, r, y, node)
			writer := certificateWorkload(t, r, manifests.PolicyDeliveryComponent)
			cfg.Certificates.AdditionalGatewayAccounts = []api.GatewayAccount{
				{Username: "demo", Permissions: []string{"/example.v1.Service/Read"}},
			}
			switch mode {
			case "stop":
				cfg.Stop = true
			case "report-only":
				y.Spec.AutoSync = helpers.PtrFalse()
			case "disabled":
				y.Spec.Enabled = helpers.PtrFalse()
			}
			if mode == "report-only" || mode == "disabled" {
				y.Generation++
				if err := r.Update(t.Context(), y); err != nil {
					t.Fatal(err)
				}
			}
			publishCertificateConfig(t, r, cfg)
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(y)})
			if err != nil {
				t.Fatal(err)
			}
			latestProjection, _ := readPolicyConfigMap(t, r, y, node)
			latestWriter := certificateWorkload(t, r, manifests.PolicyDeliveryComponent)
			if latestProjection.ResourceVersion != projection.ResourceVersion {
				t.Fatalf("policy projection changed while %s", mode)
			}
			if mode == "disabled" {
				if !deploymentReplicasAreZero(latestWriter) ||
					!reflect.DeepEqual(latestWriter.Spec.Template, writer.Spec.Template) {
					t.Fatal("expected replica-only drain for the writer")
				}
			} else if latestWriter.ResourceVersion != writer.ResourceVersion {
				t.Fatalf("writer changed while %s", mode)
			}
		})
	}
}

func TestOnlinePolicyProjectsExactSSHBinaryDataAndRemoval(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	source := createReviewSSHTrust(t, r, y)
	base := bytes.TrimSpace([]byte(source.Data["ssh-ca.pub"]))
	expected := append(bytes.Clone(base), ' ', 0xff, '\r', '\n')
	source.Data = nil
	source.BinaryData = map[string][]byte{"ssh-ca.pub": expected}
	if err := r.Update(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	cfg, _ := r.GlobalConfig.Get()
	convergeOnlinePolicy(t, r, y)
	_, initial := readPolicyConfigMap(t, r, y, node)
	if !bytes.Equal(initial.SSHTrust, expected) {
		t.Fatal("the projection changed the CA's bytes")
	}
	rotated := append(bytes.Clone(base), ' ', 0xfe, '\r', '\n')
	source.BinaryData["ssh-ca.pub"] = rotated
	if err := r.Update(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, y)
	_, updated := readPolicyConfigMap(t, r, y, node)
	if !bytes.Equal(updated.SSHTrust, rotated) {
		t.Fatal("rotated SSH trust was not projected byte-for-byte")
	}
	cfg.Certificates.SSHTrustBundle = nil
	publishCertificateConfig(t, r, cfg)
	reconcileCertificates(t, r, y)
	_, removed := readPolicyConfigMap(t, r, y, node)
	if len(removed.SSHTrust) != 0 {
		t.Fatal("removing SSH trust did not replace the projection")
	}
}

func convergeOnlinePolicy(t *testing.T, r *YanetReconciler, y *api.Yanet) {
	t.Helper()
	reconcileCertificates(t, r, y)
	markCertificatesIssued(t, r)
	reconcileCertificates(t, r, y)
	readyCertificateDeployments(t, r)
	reconcileCertificates(t, r, y)
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(y), y); err != nil {
		t.Fatal(err)
	}
}

func readPolicyConfigMap(t *testing.T, r *YanetReconciler, y *api.Yanet, node *corev1.Node) (*corev1.ConfigMap, credentials.OnlinePolicyBundle) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{
		Namespace: y.Namespace, Name: manifests.PolicyConfigMapName(string(y.UID), string(node.UID)),
	}
	if err := r.Get(t.Context(), key, cm); err != nil {
		t.Fatal(err)
	}
	if !controlledByYanet(cm, y) {
		t.Fatal("policy projection is not owned by the installation")
	}
	bundle, err := credentials.DecodeOnlinePolicyBundle([]byte(cm.Data[credentials.PolicyBundleKey]))
	if err != nil {
		t.Fatal(err)
	}
	return cm, bundle
}

func TestOnlinePolicyUpdatesWithoutDeploymentWritesOrCertificateReadiness(t *testing.T) {
	r, y, node := certificateEnvironment(t)
	other := node.DeepCopy()
	other.ObjectMeta = metav1.ObjectMeta{Name: "other.example.test", UID: "other-node-uid"}
	if err := r.Create(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	cfg, _ := r.GlobalConfig.Get()
	numa := int32(2)
	cfg.Components.Controlplane.Numa = &numa
	cfg.UpdateWindow = 1800
	cfg.Components.Operators = []api.OperatorSpec{{Name: "dual",
		Containers: []api.OperatorContainer{{Name: "dual", Image: api.ImageRef{Name: "dual", Tag: "v1"}}}}}
	standby := api.NamedPatch{Name: "standby"}
	standby.Patch.Raw = []byte(`{"spec":{"replicas":0}}`)
	cfg.Patches = append(cfg.Patches, standby)
	cfg.BoxTypes[0].Operators = map[string]api.BoxOperator{"dual": {Patches: []string{"standby"}}}
	cfg.Certificates.Profiles = append(cfg.Certificates.Profiles,
		api.CertificateProfile{Name: "dual-server", Component: "dual", Container: "dual", MountPath: "/certs/dual-server",
			Usage: "server", DNSNames: []string{"{node}"}},
		api.CertificateProfile{Name: "dual-client", Component: "dual", Container: "dual", MountPath: "/certs/dual-client",
			Usage: "client", GatewayPermissions: []string{"/example.v1.Service/Read"}},
	)
	publishCertificateConfig(t, r, cfg)
	convergeOnlinePolicy(t, r, y)
	onBothNodes := []*corev1.Node{node, other}
	for _, n := range onBothNodes {
		_, bundle := readPolicyConfigMap(t, r, y, n)
		want := api.CertificateURI(cfg.Certificates.TrustDomain, y.Namespace, string(y.UID), string(n.UID), "dual-client")
		if len(bundle.Accounts) != 1 || bundle.Accounts[0].Username != want {
			t.Fatalf("Node %s lost the wired disabled client's grants: %+v", n.Name, bundle)
		}
	}

	before := &appsv1.DeploymentList{}
	if err := r.List(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	numGateways := 0
	for _, d := range before.Items {
		if d.Labels[manifests.LabelComponent] == "controlplane" {
			numGateways++
			if len(manifests.OnlinePolicyTargets(&d)) != 1 {
				t.Fatalf("%s has no managed runtime reader", d.Name)
			}
			variables := d.Spec.Template.Spec.Containers[0].Env
			for _, expected := range []corev1.EnvVar{
				{Name: "YANET_GATEWAY_AUTH_MODE", Value: "enabled"},
				{Name: "YANET_GATEWAY_AUTH_IDENTITY_PROVIDERS_0_TYPE", Value: "file"},
				{Name: "YANET_GATEWAY_AUTH_IDENTITY_PROVIDERS_0_PATH", Value: "/var/lib/yanet2/gateway-policy/identities.yaml"},
				{Name: "YANET_GATEWAY_AUTH_IDENTITY_PROVIDERS_0_REFRESH_INTERVAL", Value: "5s"},
				{Name: "YANET_GATEWAY_AUTH_PERMISSIONS_PATH", Value: "/var/lib/yanet2/gateway-policy/permissions.yaml"},
				{Name: "YANET_GATEWAY_AUTH_PERMISSIONS_REFRESH_INTERVAL", Value: "5s"},
			} {
				if !slices.Contains(variables, expected) {
					t.Fatalf("%s does not configure upstream file polling: missing %+v", d.Name, expected)
				}
			}
		}
	}
	if numGateways != 4 {
		t.Fatalf("expected two NUMA gateways per Node, got %d", numGateways)
	}
	var writes []string
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if d, ok := obj.(*appsv1.Deployment); ok {
				writes = append(writes, "create "+d.Name)
			}
			return cl.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if d, ok := obj.(*appsv1.Deployment); ok {
				writes = append(writes, "update "+d.Name)
			}
			return cl.Update(ctx, obj, opts...)
		},
	})

	r.lastUpdateTS = time.Now()
	r.lastUpdateHost = "unrelated.example.test"
	cfg.Certificates.AdditionalGatewayAccounts = []api.GatewayAccount{{Username: "alice", Permissions: []string{"/example.v1.Service/Write"}}}
	publishCertificateConfig(t, r, cfg)
	reconcileCertificates(t, r, y)
	projected := map[string]map[string]string{}
	for _, n := range onBothNodes {
		cm, bundle := readPolicyConfigMap(t, r, y, n)
		projected[n.Name] = cm.Data
		if len(bundle.Accounts) != 2 || bundle.Accounts[0].Username != "alice" {
			t.Fatalf("Node %s did not receive the grant: %+v", n.Name, bundle)
		}
	}

	// Changing the running server inventory preserves policy data. Leave both
	// of the new role's certificates unissued.
	y.Spec.Components = &api.YanetComponentsOverride{Operators: map[string]api.YanetComponentOverride{
		"dual": {Enabled: helpers.PtrTrue()},
	}}
	y.Generation++
	if err := r.Update(t.Context(), y); err != nil {
		t.Fatal(err)
	}
	reconcileCertificates(t, r, y)
	for _, n := range onBothNodes {
		cm, _ := readPolicyConfigMap(t, r, y, n)
		if !reflect.DeepEqual(cm.Data, projected[n.Name]) {
			t.Fatalf("pending dual-role server changed authorization on %s", n.Name)
		}
	}
	if count := len(listCertificates(t, r)); count != 6 {
		t.Fatalf("test did not reach unrelated certificate issuance: got %d Certificates", count)
	}

	cfg.Certificates.AdditionalGatewayAccounts = nil
	cfg.Certificates.Profiles[2].GatewayPermissions = nil
	publishCertificateConfig(t, r, cfg)
	reconcileCertificates(t, r, y)
	for _, n := range onBothNodes {
		_, bundle := readPolicyConfigMap(t, r, y, n)
		if bundle.Accounts == nil || len(bundle.Accounts) != 0 {
			t.Fatalf("Node %s did not receive an explicit empty policy: %+v", n.Name, bundle)
		}
	}
	if len(writes) != 0 {
		t.Fatalf("policy edits and pending issuance wrote Deployment objects: %v", writes)
	}
	for _, old := range before.Items {
		current := &appsv1.Deployment{}
		if err := r.Get(t.Context(), client.ObjectKeyFromObject(&old), current); err != nil {
			t.Fatal(err)
		}
		if current.ResourceVersion != old.ResourceVersion || !reflect.DeepEqual(current.Spec, old.Spec) {
			t.Fatalf("Deployment changed: %s", old.Name)
		}
	}
}
