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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
)

// YanetConfigReconciler owns shared Services declared by the singleton palette.
type YanetConfigReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

//+kubebuilder:rbac:groups=yanet.yanet-platform.io,resources=yanetconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=yanet.yanet-platform.io,resources=yanetconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=yanet.yanet-platform.io,resources=yanetconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=yanet.yanet-platform.io,resources=yanets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete

// Reconcile reconciles Services against the cluster-scoped palette.
func (r *YanetConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("yanetconfig", req.NamespacedName)

	cfg, err := readYanetConfig(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cfg == nil {
		return ctrl.Result{}, nil
	}

	if cfg.Spec.Stop {
		logger.Info("YanetConfig.spec.stop is true, skipping shared Service reconcile")
		return ctrl.Result{}, nil
	}
	if err := r.reconcileSharedServices(ctx, cfg, logger); err != nil {
		if errors.Is(err, errGlobalStop) {
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to reconcile shared Services")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func readYanetConfig(ctx context.Context, reader client.Reader, opts ...client.GetOption) (*yanetv1alpha1.YanetConfig, error) {
	cfg := &yanetv1alpha1.YanetConfig{}
	err := reader.Get(ctx, client.ObjectKey{Name: yanetv1alpha1.YanetConfigName}, cfg, opts...)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read YanetConfig/%s: %w", yanetv1alpha1.YanetConfigName, err)
	}
	return cfg, nil
}

var errGlobalStop = errors.New("YanetConfig.spec.stop is true")

// checkGlobalStop reads the manager's informer cache at each write boundary.
// A stale reconcile cannot republish its old flag, and cache updates do not
// wait for either worker to finish. A request already in flight is unaffected.
func checkGlobalStop(ctx context.Context, reader client.Reader) error {
	// Only read the flag: copying the palette at every write is unnecessary.
	cfg, err := readYanetConfig(ctx, reader, client.UnsafeDisableDeepCopy)
	if err != nil {
		return err
	}
	if cfg != nil && cfg.Spec.Stop {
		return errGlobalStop
	}
	return nil
}

// SetupWithManager wires the controller to watch v1alpha1.YanetConfig.
func (r *YanetConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&yanetv1alpha1.YanetConfig{}).
		Watches(&yanetv1alpha1.Yanet{}, handler.EnqueueRequestsFromMapFunc(enqueueYanetConfigSingleton)).
		Owns(&corev1.Service{}).
		Complete(r)
}

func enqueueYanetConfigSingleton(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: yanetv1alpha1.YanetConfigName},
	}}
}
