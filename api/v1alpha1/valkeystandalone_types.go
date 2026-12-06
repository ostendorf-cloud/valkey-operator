// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ValkeyStandaloneSpec defines the desired state of ValkeyStandalone.
//
// A standalone instance is one primary, optionally with read replicas that replicate from it
// asynchronously. When no member reports the primary role, the operator promotes the reachable
// replica with the highest replication offset. Writes that no replica had received are lost. There
// is no sentinel, so the operator never resolves a split primary: it reports the split and waits
// for a person. Use ValkeySentinel for failover decided by a sentinel quorum.
type ValkeyStandaloneSpec struct {
	ValkeyCommonSpec `json:",inline"`

	// replicas is the number of read replicas alongside the single primary. Zero is a lone
	// instance. Replicas serve reads and are the candidates the operator promotes when the
	// primary is gone.
	// +optional
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=16
	Replicas int32 `json:"replicas,omitempty"`
}

// ValkeyStandaloneStatus defines the observed state of ValkeyStandalone.
type ValkeyStandaloneStatus struct {
	ValkeyCommonStatus `json:",inline"`

	// primary is the pod currently holding the primary role.
	// +optional
	Primary string `json:"primary,omitempty"`

	// readyReplicas is the number of read replicas in sync with the primary.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=vks,categories=valkey
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Primary",type=string,JSONPath=`.status.primary`
// +kubebuilder:printcolumn:name="Persistent",type=boolean,JSONPath=`.status.persistent`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ValkeyStandalone is one Valkey primary with optional read replicas.
type ValkeyStandalone struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ValkeyStandalone
	// +required
	Spec ValkeyStandaloneSpec `json:"spec"`

	// status defines the observed state of ValkeyStandalone
	// +optional
	Status ValkeyStandaloneStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeyStandaloneList contains a list of ValkeyStandalone
type ValkeyStandaloneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeyStandalone `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeyStandalone{}, &ValkeyStandaloneList{})
		return nil
	})
}
