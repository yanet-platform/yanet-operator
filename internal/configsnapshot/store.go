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

// Package configsnapshot shares the singleton palette between controllers.
package configsnapshot

import (
	"context"
	"errors"
	"sync"

	yanetv1alpha1 "github.com/yanet-platform/yanet-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Store publishes isolated snapshots of YanetConfig. Its zero value is unloaded.
type Store struct {
	mu                 sync.Mutex
	spec               yanetv1alpha1.YanetConfigSpec
	loaded             bool
	started, published uint64
}

// Refresh reads the singleton and publishes its spec unless a later refresh
// has already published. A failed read clears the snapshot; NotFound is not
// an error. The returned object is the result of this call's own read.
func (s *Store) Refresh(ctx context.Context, reader client.Reader) (*yanetv1alpha1.YanetConfig, error) {
	if s == nil {
		return nil, errors.New("YanetConfig snapshot store is nil")
	}
	s.mu.Lock()
	s.started++
	seq := s.started
	s.mu.Unlock()

	cfg := &yanetv1alpha1.YanetConfig{}
	err := reader.Get(ctx, client.ObjectKey{Name: yanetv1alpha1.YanetConfigName}, cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq > s.published {
		s.published = seq
		s.loaded = err == nil
		s.spec = yanetv1alpha1.YanetConfigSpec{}
		if s.loaded {
			s.spec = *cfg.Spec.DeepCopy()
		}
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// Get returns an independent spec. An existing singleton is loaded even with
// no box types, matching the previous installation reconcile's API fallback.
func (s *Store) Get() (yanetv1alpha1.YanetConfigSpec, bool) {
	if s == nil {
		return yanetv1alpha1.YanetConfigSpec{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.spec.DeepCopy(), s.loaded
}

// Stopped reports the current global stop flag.
func (s *Store) Stopped() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec.Stop
}

// Set seeds a loaded snapshot for tests or wiring without reading the API.
func (s *Store) Set(spec yanetv1alpha1.YanetConfigSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
	s.published = s.started
	s.spec = *spec.DeepCopy()
	s.loaded = true
}
