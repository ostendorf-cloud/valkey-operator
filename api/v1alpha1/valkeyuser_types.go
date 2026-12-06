// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TargetKind is the kind a ValkeyUser attaches to.
// +kubebuilder:validation:Enum=ValkeyStandalone;ValkeySentinel;ValkeyCluster
type TargetKind string

const (
	// TargetStandalone attaches the user to a ValkeyStandalone.
	TargetStandalone TargetKind = "ValkeyStandalone"
	// TargetSentinel attaches the user to a ValkeySentinel.
	TargetSentinel TargetKind = "ValkeySentinel"
	// TargetCluster attaches the user to a ValkeyCluster.
	TargetCluster TargetKind = "ValkeyCluster"
)

// TargetReference names the Valkey resource a user is created on. Namespace is deliberately
// absent: a user is created in the same namespace as its target, so a Secret in one namespace
// cannot be used to mint credentials against an instance in another.
type TargetReference struct {
	// kind of the target resource.
	// +required
	Kind TargetKind `json:"kind"`

	// name of the target resource.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ACLSpec is the permission set, expressed in Valkey ACL rule syntax. The operator passes the
// patterns through rather than inventing its own language, so the upstream ACL documentation
// applies unchanged.
type ACLSpec struct {
	// keyPatterns the user may touch, for example "cache:*". Empty grants no key access.
	// +optional
	// +listType=atomic
	KeyPatterns []string `json:"keyPatterns,omitempty"`

	// channelPatterns for pub/sub. Empty grants no channel access.
	// +optional
	// +listType=atomic
	ChannelPatterns []string `json:"channelPatterns,omitempty"`

	// commandRules in ACL syntax, for example "+@read" or "-flushall", applied in order after
	// the user starts from no permissions at all.
	// +optional
	// +listType=atomic
	CommandRules []string `json:"commandRules,omitempty"`
}

// ValkeyUserSpec defines the desired state of ValkeyUser.
//
// A scoped ACL user on an existing Valkey resource, so an application gets its own credentials
// without anyone editing the Valkey resource or sharing the default password.
type ValkeyUserSpec struct {
	// targetRef is the Valkey resource this user is created on, in the same namespace. Immutable:
	// the operator removes the account only from the current target, so a changed reference
	// would leave the account behind on the old one.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetRef is immutable"
	TargetRef TargetReference `json:"targetRef"`

	// username as it exists in Valkey. Immutable: changing it would orphan the old user rather
	// than rename it, so the operator rejects the change instead of leaving a stray account
	// behind.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9._-]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="username is immutable"
	Username string `json:"username"`

	// passwordSecretRef names a Secret holding this user's password. Left empty, the operator
	// generates one and reports its name in the status.
	// +optional
	PasswordSecretRef *corev1.LocalObjectReference `json:"passwordSecretRef,omitempty"`

	// passwordKey is the key inside that Secret.
	// +optional
	// +kubebuilder:default=password
	PasswordKey string `json:"passwordKey,omitempty"`

	// acl is the permission set. The user starts with no permissions and receives exactly what
	// is listed here.
	// +optional
	ACL ACLSpec `json:"acl,omitzero"`

	// enabled activates the user. Set it to false to lock the account out without deleting it
	// and losing the ACL definition.
	// +optional
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`
}

// ValkeyUserStatus defines the observed state of ValkeyUser.
type ValkeyUserStatus struct {
	// observedGeneration is the generation of the spec this status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions is the current state. Ready is true once the ACL is applied on every member
	// that has to carry it.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// passwordSecretName is the Secret holding the password, referenced or generated.
	// +optional
	PasswordSecretName string `json:"passwordSecretName,omitempty"`

	// appliedToMembers is how many members carry the current ACL. In cluster mode the ACL has to
	// reach every node, so a number below the member count means some nodes still reject the
	// user.
	// +optional
	AppliedToMembers int32 `json:"appliedToMembers,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=vku,categories=valkey
// +kubebuilder:printcolumn:name="Username",type=string,JSONPath=`.spec.username`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetRef.name`
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.targetRef.kind`
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ValkeyUser is a scoped ACL user on a Valkey resource.
type ValkeyUser struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ValkeyUser
	// +required
	Spec ValkeyUserSpec `json:"spec"`

	// status defines the observed state of ValkeyUser
	// +optional
	Status ValkeyUserStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ValkeyUserList contains a list of ValkeyUser
type ValkeyUserList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ValkeyUser `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ValkeyUser{}, &ValkeyUserList{})
		return nil
	})
}
