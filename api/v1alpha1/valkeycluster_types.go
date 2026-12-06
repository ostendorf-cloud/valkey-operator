// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReshardPolicy selects how a change to the shard count is carried out. Slot migration moves real
// data between nodes and cannot be rolled back cleanly, so the direction matters.
// +kubebuilder:validation:Enum=Automatic;Manual
type ReshardPolicy string

const (
	// ReshardAutomatic migrates slots as soon as the shard count changes, but only while the
	// cluster reports healthy and no migration is already in flight.
	ReshardAutomatic ReshardPolicy = "Automatic"
	// ReshardManual records the pending change in the status and waits for an explicit
	// confirmation annotation before moving any slot.
	ReshardManual ReshardPolicy = "Manual"
)

// ReshardAnnotation confirms a pending shard change when the policy is Manual. Its value has to
// be the shard count being approved, so a stale annotation cannot approve a later change.
const ReshardAnnotation = "valkey.ostendorf.cloud/approve-shards"

// ValkeyClusterSpec defines the desired state of ValkeyCluster.
//
// Sharded Valkey: the keyspace is split into 16384 slots spread over the shards, and each shard
// is one primary with its own replicas. Clients have to speak the cluster protocol. Choose this
// when the data set or the throughput exceeds one node, not for availability alone, because
// ValkeySentinel fails over with a simpler client.
type ValkeyClusterSpec struct {
	ValkeyCommonSpec `json:",inline"`

	// shards is the number of primaries the 16384 slots are divided over. Raising it moves slots
	// onto the new shards; lowering it drains slots off the removed ones first.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=3
	// +kubebuilder:validation:Maximum=64
	Shards int32 `json:"shards,omitempty"`

	// replicasPerShard is how many replicas each primary gets. Zero means a single node failure
	// loses that shard's slots, so the cluster refuses writes for part of the keyspace.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	ReplicasPerShard int32 `json:"replicasPerShard,omitempty"`

	// reshardPolicy decides whether a shard count change migrates slots on its own. Under Manual
	// the change waits until the resource carries the annotation
	// valkey.ostendorf.cloud/approve-shards with the new shard count as its value.
	// +optional
	// +kubebuilder:default=Automatic
	ReshardPolicy ReshardPolicy `json:"reshardPolicy,omitempty"`

	// allowDataLossOnScaleIn permits removing a shard whose slots could not be fully drained.
	// Off by default, because the honest failure is a stuck scale in rather than silently
	// dropped keys.
	// +optional
	// +kubebuilder:default=false
	AllowDataLossOnScaleIn bool `json:"allowDataLossOnScaleIn"`
}

// ShardStatus is one observed shard.
type ShardStatus struct {
	// index of the shard, stable for the life of the shard.
	// +required
	Index int32 `json:"index"`

	// primary is the pod currently holding the shard's primary role.
	// +optional
	Primary string `json:"primary,omitempty"`

	// slots assigned to this shard, in the "start-end" form the cluster reports.
	// +optional
	// +listType=atomic
	Slots []string `json:"slots,omitempty"`

	// readyReplicas in sync with this shard's primary.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
}

// ValkeyClusterStatus defines the observed state of ValkeyCluster.
type ValkeyClusterStatus struct {
	ValkeyCommonStatus `json:",inline"`

	// shards is the observed state per shard.
	// +optional
	// +listType=atomic
	Shards []ShardStatus `json:"shards,omitempty"`

	// slotsAssigned is how many of the 16384 slots are currently served. Anything below 16384
	// means part of the keyspace is unavailable.
	// +optional
	SlotsAssigned int32 `json:"slotsAssigned,omitempty"`

	// pendingShards is a shard count change waiting for approval under the Manual policy.
	// +optional
	PendingShards *int32 `json:"pendingShards,omitempty"`

	// reshardInProgress is true while slots are moving. An upgrade waits for this to clear.
	// +optional
	ReshardInProgress bool `json:"reshardInProgress"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=vkc,categories=valkey
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Shards",type=integer,JSONPath=`.spec.shards`
// +kubebuilder:printcolumn:name="Slots",type=integer,JSONPath=`.status.slotsAssigned`
// +kubebuilder:printcolumn:name="Resharding",type=boolean,JSONPath=`.status.reshardInProgress`
// +kubebuilder:printcolumn:name="Persistent",type=boolean,JSONPath=`.status.persistent`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ValkeyCluster is a sharded Valkey cluster.
type ValkeyCluster struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ValkeyCluster
	// +required
	Spec ValkeyClusterSpec `json:"spec"`

	// status defines the observed state of ValkeyCluster
	// +optional
	Status ValkeyClusterStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeyClusterList contains a list of ValkeyCluster
type ValkeyClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeyCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeyCluster{}, &ValkeyClusterList{})
		return nil
	})
}
