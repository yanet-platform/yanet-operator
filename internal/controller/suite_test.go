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
	"crypto/tls"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/configsnapshot"
	//+kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var cfg *rest.Config
var k8sClient client.Client
var testEnv *envtest.Environment
var ctx context.Context
var cancel context.CancelFunc
var globalConfig *configsnapshot.Store
var managerDone chan error

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		// Install the ValidatingWebhookConfiguration manifests so the
		// apiserver actually calls our webhook on Create/Update. envtest
		// generates the serving cert/key and patches the caBundle for us.
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "config", "webhook")},
		},
	}

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = yanetv1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	//+kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// Start manager. Webhook server has to bind to the host:port that
	// envtest configured for the ValidatingWebhookConfiguration, and use
	// the cert/key envtest generated; otherwise admission calls will
	// fail with TLS or connection errors.
	whOpts := testEnv.WebhookInstallOptions
	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    whOpts.LocalServingHost,
			Port:    whOpts.LocalServingPort,
			CertDir: whOpts.LocalServingCertDir,
		}),
	})
	Expect(err).ToNot(HaveOccurred())

	// Register the validating webhooks used by the installed CRDs.
	Expect(yanetv1alpha1.SetupYanetWebhookWithManager(k8sManager)).To(Succeed())
	Expect(yanetv1alpha1.SetupYanetConfigWebhookWithManager(k8sManager)).To(Succeed())

	// Wire the installation and palette controllers to the same snapshot.
	globalConfig = &configsnapshot.Store{}
	err = (&YanetReconciler{
		Client:       k8sManager.GetClient(),
		Scheme:       k8sManager.GetScheme(),
		Recorder:     k8sManager.GetEventRecorder("yanet-controller"),
		GlobalConfig: globalConfig,
	}).SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	err = (&YanetConfigReconciler{
		Client:       k8sManager.GetClient(),
		Scheme:       k8sManager.GetScheme(),
		GlobalConfig: globalConfig,
	}).SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	managerDone = make(chan error, 1)
	go func() {
		managerDone <- k8sManager.Start(ctx)
	}()

	// Wait until the webhook server is reachable before yielding control
	// to the specs. Otherwise the very first Create may race the TLS
	// listener.
	Eventually(func() error {
		conn, dialErr := tls.Dial("tcp",
			net.JoinHostPort(whOpts.LocalServingHost, strconv.Itoa(whOpts.LocalServingPort)),
			&tls.Config{InsecureSkipVerify: true}, // #nosec G402 — test-only
		)
		if dialErr != nil {
			return dialErr
		}
		_ = conn.Close()
		return nil
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

})

var _ = AfterSuite(func() {
	By("canceling the context")
	cancel()
	if managerDone != nil {
		var managerErr error
		Eventually(managerDone, 30*time.Second).Should(Receive(&managerErr), "manager must exit before stopping envtest")
		Expect(managerErr).NotTo(HaveOccurred(), "failed to run manager")
	}

	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})
