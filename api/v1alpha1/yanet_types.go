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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// YanetSpec is the per-installation CR. Everything a "box" looks like
// (which components are deployed and how they are patched) is defined
// in YanetConfig.spec.boxTypes[<boxType>]. This CR is intentionally
// tiny: it only selects the target nodes and references a boxType.
//
// No patches and no inline component specs are accepted here. The only
// per-installation customisation knobs are typed point-overrides for images,
// enablement, controlplane NUMA selection, hugepages and dataplane networks.
// Native sidecars can also be disabled through components.dataplane.sidecars.
type YanetSpec struct {
	// BoxType selects a boxType definition from
	// YanetConfig.spec.boxTypes[]. Required.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	BoxType string `json:"boxType"`

	// NodeSelector restricts the installation to a subset of nodes.
	// Empty selector matches all nodes (use with care).
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Enabled is the "scale-to-zero" switch for the whole
	// installation. When false, the operator still renders every
	// Deployments and ConfigMaps (so generated specs can be inspected and
	// patches still apply), but forces replicas=0
	// on every Deployment regardless of per-component overrides. Shared Services
	// remain available for the box-type roles. Use this to verify the rendered
	// spec without actually running pods. Defaults to true.
	//
	// To freeze the operator's view of the CR (keep existing
	// Deployments untouched, including hand edits) use
	// AutoSync=false instead.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// AutoSync enables automatic synchronization. When false, the
	// reconciler reports drift via Status without touching the
	// generated Deployments — including not creating missing
	// Deployments and not pruning orphans. Hand edits to managed
	// Deployments are preserved. Defaults to false.
	// +optional
	AutoSync *bool `json:"autoSync,omitempty"`

	// ImageTag replaces inherited and explicit tags, including digest pins, on
	// all declared component images for this installation. Explicit container
	// tags in this Yanet take precedence. Patches that substitute the image
	// repository or tag are left unchanged by ImageTag. Empty means inherit.
	// +kubebuilder:validation:Pattern=`^([a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127})?$`
	// +optional
	ImageTag string `json:"imageTag,omitempty"`

	// Components offers narrow, per-installation overrides for
	// individual components: images, enabled flags, controlplane NUMA selection
	// and the dataplane's hugepages and complete network attachment list.
	// General annotations and other resources live in YanetConfig patches.
	// +optional
	Components *YanetComponentsOverride `json:"components,omitempty"`
}

// YanetComponentsOverride holds typed per-installation overrides for the fixed
// workload components and dynamic operators (by name).
type YanetComponentsOverride struct {
	// +optional
	Controlplane *YanetControlplaneOverride `json:"controlplane,omitempty"`
	// +optional
	Dataplane *YanetDataplaneOverride `json:"dataplane,omitempty"`
	// +optional
	BirdAdapter *YanetComponentOverride `json:"birdAdapter,omitempty"`
	// Operators keyed by OperatorSpec.Name.
	// +optional
	Operators map[string]YanetComponentOverride `json:"operators,omitempty"`
}

// YanetComponentOverride is the only per-installation customisation
// surface for a component. Anything broader belongs to a patch.
type YanetComponentOverride struct {
	// Enabled toggles this component for this installation only.
	// true → replicas=1, false → replicas=0 (component still
	// rendered, but with zero pods).
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Containers overrides image.name and image.tag per container, keyed by
	// container name. Single-container fixed components use their rendered
	// container name. The dataplane accepts only "dataplane". Operators use
	// YanetConfig.spec.components.operators[].containers[].name.
	// Registry/prefix come from the palette image, falling back to
	// YanetConfig.spec.images.
	// +optional
	Containers map[string]YanetContainerOverride `json:"containers,omitempty"`
}

// YanetDataplaneOverride separates the primary container from named sidecars.
type YanetDataplaneOverride struct {
	YanetComponentOverride `json:",inline"`

	// Hugepages replaces the palette request for this installation.
	// Omitted/null inherits. A size with omitted/zero count uses the node's
	// allocatable pool; a positive count is an explicit reservation.
	// +optional
	Hugepages *Hugepages `json:"hugepages,omitempty"`

	// Networks replaces the palette's complete list of Multus attachments.
	// Omitted/null inherits; [] explicitly removes the declared attachments.
	// Do not omit an empty list during serialization: it is an explicit override.
	// +optional
	// +listType=atomic
	Networks []NetworkAttachment `json:"networks"`

	// Sidecars overrides enabled and image name/tag for each selected sidecar.
	// +optional
	Sidecars map[string]YanetContainerOverride `json:"sidecars,omitempty"`
}

// YanetContainerOverride is the per-installation image override for one
// rendered container.
type YanetContainerOverride struct {
	// Enabled may only be set under the dataplane sidecars map.
	// The dataplane field itself uses the component-level Enabled
	// switch because a Pod cannot run without its primary container.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// +optional
	Name string `json:"name,omitempty"`

	// +optional
	Tag string `json:"tag,omitempty"`
}

// YanetControlplaneOverride is the controlplane flavour of
// YanetComponentOverride. On top of the common enabled/image knobs it
// carries the per-installation NUMA opt-out.
type YanetControlplaneOverride struct {
	YanetComponentOverride `json:",inline"`

	// DisabledNuma replaces (does NOT merge with)
	// YanetConfig.spec.components.controlplane.disabledNuma for
	// this installation. Use it for hosts whose NUMA layout differs
	// from the cluster-wide default — typically a NUMA domain with
	// no NIC, where the dataplane runs no instance and a
	// controlplane would have no peer to attach to.
	//
	// The scope is the whole Yanet CR, so it applies to every node
	// matched by spec.nodeSelector. For a host with a unique layout
	// create a dedicated Yanet CR selecting just that node.
	//
	// An empty (but non-nil) list explicitly clears the cluster-wide
	// default, re-enabling every NUMA index. Leave the field unset
	// or null to inherit the default. Do not omit empty lists on encoding:
	// controller updates must preserve the explicit clear.
	// +optional
	DisabledNuma []int32 `json:"disabledNuma"`
}

// ImageRef identifies a palette image. Registry, prefix and tag default to
// YanetConfig.spec.images but can be overridden independently for each image.
type ImageRef struct {
	// Registry overrides the global registry. Nil inherits the global value;
	// an explicit empty string omits the registry segment.
	// +optional
	Registry *string `json:"registry,omitempty"`

	// Prefix overrides the global prefix. Nil inherits the global value;
	// an explicit empty string omits the prefix segment.
	// +optional
	Prefix *string `json:"prefix,omitempty"`

	// Name is the image name without registry/prefix/tag.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`

	// Tag overrides the global image tag. Empty inherits ImagesSpec.Tag.
	// +optional
	Tag string `json:"tag,omitempty"`
}

// YanetStatus describes the observed state of a Yanet installation.
type YanetStatus struct {
	// Pods groups managed Pod names by phase.
	// +optional
	Pods map[corev1.PodPhase][]string `json:"pods,omitempty"`

	// Sync summarises Deployments by sync state.
	// +optional
	Sync SyncStatus `json:"sync,omitempty"`

	// Conditions hold latest observations.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// NodesStatus tracks status per node.
	// +optional
	NodesStatus map[string]NodeStatus `json:"nodesStatus,omitempty"`

	// Services lists managed Service names.
	// +optional
	Services []string `json:"services,omitempty"`

	// Version lists the distinct declared image tags of running dataplane
	// containers, sorted and comma-separated. Several values mean that more
	// than one tag is running, for example during a rollout or with autoSync disabled.
	// +optional
	Version string `json:"version,omitempty"`

	// Announcer reports the observed announcer container across nodes, not
	// route advertisements. Partial means some target nodes lack a running
	// announcer. Off means none is requested or running. Unknown means the
	// observation could not be completed.
	// +kubebuilder:validation:Enum=Running;Partial;Stopped;Off;Unknown
	// +optional
	Announcer string `json:"announcer,omitempty"`
}

// SyncStatus summarises generated Deployments by sync state.
type SyncStatus struct {
	// +optional
	Synced []string `json:"synced,omitempty"`
	// +optional
	OutOfSync []string `json:"outofsync,omitempty"`
	// +optional
	SyncWaiting []string `json:"syncwaiting,omitempty"`
	// +optional
	Error []string `json:"error,omitempty"`
	// +optional
	Disabled []string `json:"disabled,omitempty"`
}

// NodeStatus carries per-node status.
type NodeStatus struct {
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// +optional
	LastUpdateTime *metav1.Time `json:"lastUpdateTime,omitempty"`

	// Deployments maps Deployment name to a short status string.
	// +optional
	Deployments map[string]string `json:"deployments,omitempty"`

	// NumaCount records the number of controlplane Deployments
	// generated for this node.
	// +optional
	NumaCount int32 `json:"numaCount,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:path=yanets,shortName=ynt,categories=yanet
//+kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="metadata.name must fit in a 63-character workload label"
//+kubebuilder:printcolumn:name="BoxType",type=string,JSONPath=`.spec.boxType`
//+kubebuilder:printcolumn:name="AutoSync",type=boolean,JSONPath=`.spec.autoSync`
//+kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
//+kubebuilder:printcolumn:name="Announcer",type=string,JSONPath=`.status.announcer`
//+kubebuilder:printcolumn:name="Available",type=string,JSONPath=`.status.conditions[?(@.type=="Available")].status`
//+kubebuilder:printcolumn:name="Progressing",type=string,JSONPath=`.status.conditions[?(@.type=="Progressing")].status`
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Yanet is the Schema for the yanets API.
type Yanet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   YanetSpec   `json:"spec,omitempty"`
	Status YanetStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// YanetList contains a list of Yanet.
type YanetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Yanet `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Yanet{}, &YanetList{})
}
