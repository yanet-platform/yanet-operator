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
	"testing"

	"errors"
	"reflect"
	"sync"
	"time"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	"github.com/yanet-platform/yanet-operator/internal/configsnapshot"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestInstallationReconcileRefreshesPaletteAfterConfigChange(t *testing.T) {
	cfg := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	cfg.Spec.UpdateWindow = 17
	yanet := reviewYanet()
	r, snapshot := makeReconcilerEnv(t, cfg, yanet, reviewNode())
	stale := minimalConfig()
	stale.BoxTypes[0].Name = "stale"
	snapshot.Set(stale)

	requests := r.mapConfigToYanets(context.Background(), cfg)

	if len(requests) != 1 || requests[0].Name != yanet.Name || requests[0].Namespace != yanet.Namespace {
		t.Fatalf("unexpected requests: %+v", requests)
	}
	if result, err := r.Reconcile(t.Context(), requests[0]); err != nil || result.RequeueAfter != 0 {
		t.Fatalf("installation should reconcile with the new box type: %+v, %v", result, err)
	}
}

func TestInstallationReconcileClearsSnapshotAfterConfigDelete(t *testing.T) {
	cfg := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	yanet := reviewYanet()
	r, snapshot := makeReconcilerEnv(t, cfg, yanet)
	snapshot.Set(minimalConfig())
	if err := r.Client.Delete(context.Background(), cfg); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	requests := r.mapConfigToYanets(context.Background(), cfg)

	if len(requests) != 1 {
		t.Fatalf("config deletion must enqueue Yanet resources, got %+v", requests)
	}
	if result, err := r.Reconcile(t.Context(), requests[0]); err != nil || result.RequeueAfter == 0 {
		t.Fatalf("installation should wait for a new config: %+v, %v", result, err)
	}
	if spec, loaded := snapshot.Get(); loaded || len(spec.BoxTypes) != 0 {
		t.Fatalf("snapshot was not cleared after config deletion: %+v", spec.BoxTypes)
	}
}

func TestSnapshotOlderRefreshCannotOverwriteNewerStop(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	scheme := testScheme(t)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build()
	snapshot := &configsnapshot.Store{}
	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRead) }) }
	defer release()
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			cfg := obj.(*yanetv1alpha1.YanetConfig)
			if cfg.Spec.Stop {
				return nil
			}
			close(readStarted)
			select {
			case <-releaseRead:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	firstDone := make(chan error, 1)
	go func() {
		_, err := snapshot.Refresh(testContext, cl)
		firstDone <- err
	}()
	select {
	case <-readStarted:
	case <-testContext.Done():
		t.Fatal("snapshot read did not start")
	}
	latest := &yanetv1alpha1.YanetConfig{}
	if err := base.Get(testContext, client.ObjectKeyFromObject(config), latest); err != nil {
		t.Fatalf("get config: %v", err)
	}
	latest.Spec.Stop = true
	if err := base.Update(testContext, latest); err != nil {
		t.Fatalf("set global stop: %v", err)
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := snapshot.Refresh(testContext, cl)
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("newer refresh: %v", err)
		}
	case <-testContext.Done():
		t.Fatal("newer refresh did not publish while the older read was in flight")
	}
	if !snapshot.Stopped() {
		t.Fatal("newer refresh did not publish stop")
	}
	release()
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("older refresh: %v", err)
		}
	case <-testContext.Done():
		t.Fatal("older refresh did not finish")
	}
	if !snapshot.Stopped() {
		t.Fatal("older in-flight refresh replaced the latest global stop")
	}
}

func TestYanetConfigReconcilePublishesIndependentSnapshot(t *testing.T) {
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	config.Spec.BoxTypes[0].Operators = map[string]yanetv1alpha1.BoxOperator{"route": {}}
	scheme := testScheme(t)
	var fetched *yanetv1alpha1.YanetConfig
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				fetched = obj.(*yanetv1alpha1.YanetConfig)
				return nil
			},
		}).Build()
	snapshot := &configsnapshot.Store{}
	r := &YanetConfigReconciler{Client: cl, Scheme: scheme, GlobalConfig: snapshot}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	fetched.Spec.BoxTypes[0].Name = "changed"
	delete(fetched.Spec.BoxTypes[0].Operators, "route")
	spec, _ := snapshot.Get()
	if spec.BoxTypes[0].Name != "release" {
		t.Fatal("snapshot retained a reference to the fetched slice")
	}
	if _, ok := spec.BoxTypes[0].Operators["route"]; !ok {
		t.Fatal("snapshot retained a reference to the fetched map")
	}
}

func TestYanetConfigReconcileClearsSnapshotOnRefreshError(t *testing.T) {
	for _, readErr := range []error{errors.New("config read failed"), context.Canceled} {
		t.Run(readErr.Error(), func(t *testing.T) {
			config := &yanetv1alpha1.YanetConfig{
				ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
				Spec:       minimalConfig(),
			}
			config.Spec.Stop = true
			config.Spec.UpdateWindow = 17
			scheme := testScheme(t)
			failNext := true
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if failNext {
							failNext = false
							return readErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			snapshot := &configsnapshot.Store{}
			snapshot.Set(minimalConfig())
			r := &YanetConfigReconciler{Client: cl, Scheme: scheme, GlobalConfig: snapshot}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{}); !errors.Is(err, readErr) {
				t.Fatalf("refresh failure must be returned for retry: %v", err)
			}
			spec, loaded := snapshot.Get()
			if loaded || !reflect.DeepEqual(spec, yanetv1alpha1.YanetConfigSpec{}) {
				t.Fatal("failed refresh must clear the snapshot without relying on a watch mapper")
			}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
				t.Fatalf("retry refresh: %v", err)
			}
			spec, loaded = snapshot.Get()
			if !loaded || !spec.Stop || spec.UpdateWindow != 17 {
				t.Fatal("successful retry must publish the newer snapshot after the failed read")
			}
		})
	}
}

func TestMapConfigToYanetsOnlyEnqueuesInstallations(t *testing.T) {
	testContext := context.Background()
	config := &yanetv1alpha1.YanetConfig{
		ObjectMeta: metav1.ObjectMeta{Name: yanetv1alpha1.YanetConfigName},
		Spec:       minimalConfig(),
	}
	config.Spec.Stop = true
	installation := &yanetv1alpha1.Yanet{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "yanet"},
	}
	scheme := testScheme(t)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, installation).Build()
	snapshot := &configsnapshot.Store{}
	snapshot.Set(minimalConfig())
	cl := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			t.Error("mapper must not fetch the singleton")
			return errors.New("unexpected read")
		},
	})
	r := &YanetReconciler{Client: cl, GlobalConfig: snapshot}
	requests := r.mapConfigToYanets(testContext, config)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(installation) {
		t.Fatalf("unexpected mapped requests: %+v", requests)
	}
	if spec, loaded := snapshot.Get(); !loaded || !reflect.DeepEqual(spec, minimalConfig()) {
		t.Fatal("mapper changed the published snapshot")
	}
}
