// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SentinelSpec configures the sentinel quorum that watches the Valkey members and elects a new
// primary when the current one stops answering.
// +kubebuilder:validation:XValidation:rule="self.quorum <= self.replicas",message="quorum cannot exceed the sentinel replica count"
// +kubebuilder:validation:XValidation:rule="self.quorum > self.replicas / 2",message="quorum must be a majority of the sentinel replicas, otherwise two halves can elect different primaries"
type SentinelSpec struct {
	// replicas is the number of sentinel processes. An odd number avoids a split vote; three
	// tolerates one loss, five tolerates two.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9
	Replicas int32 `json:"replicas,omitempty"`

	// quorum is how many sentinels must agree the primary is unreachable before a failover
	// starts. It must not exceed sentinel.replicas. The schema also enforces a majority, because
	// a non majority quorum permits two partitions to elect two primaries and silently diverge.
	// +optional
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=1
	Quorum int32 `json:"quorum,omitempty"`

	// downAfterMilliseconds is how long a member has to be unreachable before a sentinel counts
	// it as down.
	// +optional
	// +kubebuilder:default=5000
	// +kubebuilder:validation:Minimum=100
	DownAfterMilliseconds int32 `json:"downAfterMilliseconds,omitempty"`

	// failoverTimeoutMilliseconds bounds one failover attempt.
	// +optional
	// +kubebuilder:default=60000
	// +kubebuilder:validation:Minimum=1000
	FailoverTimeoutMilliseconds int32 `json:"failoverTimeoutMilliseconds,omitempty"`

	// resources requested per sentinel pod. Sentinels hold no data, so these are separate from
	// the member resources and much smaller.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitzero"`
}

// ValkeySentinelSpec defines the desired state of ValkeySentinel.
//
// One primary, a set of replicas, and a sentinel quorum that promotes a replica when the primary
// fails. Clients discover the current primary through sentinel, so a failover needs no client
// reconfiguration. The data set still has to fit on one node; use ValkeyCluster when it does not.
type ValkeySentinelSpec struct {
	ValkeyCommonSpec `json:",inline"`

	// replicas is the total number of Valkey members, the primary included. Three means one
	// primary and two replicas, so a failover still leaves a replica behind.
	// +optional
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=16
	Replicas int32 `json:"replicas,omitempty"`

	// sentinel configures the quorum.
	// +optional
	Sentinel SentinelSpec `json:"sentinel,omitzero"`
}

// ValkeySentinelStatus defines the observed state of ValkeySentinel.
type ValkeySentinelStatus struct {
	ValkeyCommonStatus `json:",inline"`

	// primary is the pod sentinel currently reports as primary.
	// +optional
	Primary string `json:"primary,omitempty"`

	// readyReplicas is the number of replicas in sync with that primary.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// readySentinels is the number of sentinels currently answering.
	// +optional
	ReadySentinels int32 `json:"readySentinels,omitempty"`

	// quorumReachable is false when fewer sentinels are up than the configured quorum, which
	// means no failover can happen and the topology is one primary loss away from an outage.
	// +optional
	QuorumReachable bool `json:"quorumReachable"`

	// lastFailoverTime is when sentinel last promoted a replica.
	// +optional
	LastFailoverTime *metav1.Time `json:"lastFailoverTime,omitempty"`

	// sentinelPrimaryAddress is the primary as sentinel reports it, which is what a sentinel
	// aware client is told. A disagreement with primary means a failover is in progress or
	// sentinel is watching something stale, and seeing both is the only way to tell.
	// +optional
	SentinelPrimaryAddress string `json:"sentinelPrimaryAddress,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=vksn,categories=valkey
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Primary",type=string,JSONPath=`.status.primary`
// +kubebuilder:printcolumn:name="Quorum",type=boolean,JSONPath=`.status.quorumReachable`
// +kubebuilder:printcolumn:name="Persistent",type=boolean,JSONPath=`.status.persistent`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ValkeySentinel is a Valkey primary with replicas and a sentinel quorum that fails it over.
type ValkeySentinel struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ValkeySentinel
	// +required
	Spec ValkeySentinelSpec `json:"spec"`

	// status defines the observed state of ValkeySentinel
	// +optional
	Status ValkeySentinelStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeySentinelList contains a list of ValkeySentinel
type ValkeySentinelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeySentinel `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeySentinel{}, &ValkeySentinelList{})
		return nil
	})
}
