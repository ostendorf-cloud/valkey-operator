// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func networkPolicyOwner() *valkeyv1alpha1.ValkeyStandalone {
	return &valkeyv1alpha1.ValkeyStandalone{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data", UID: "owner-uid"},
		Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
			ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{Version: "9.1"},
		},
	}
}

func controlledPolicy(owner *valkeyv1alpha1.ValkeyStandalone) *networkingv1.NetworkPolicy {
	controller := true
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      valkey.NetworkPolicyName(owner.Name),
			Namespace: owner.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: valkeyv1alpha1.GroupVersion.String(),
				Kind:       "ValkeyStandalone",
				Name:       owner.Name,
				UID:        owner.UID,
				Controller: &controller,
			}},
		},
	}
}

func TestReconcileNetworkPolicyDeletesOnlyWhatTheInstanceControls(t *testing.T) {
	tests := []struct {
		name        string
		existing    func(*valkeyv1alpha1.ValkeyStandalone) *networkingv1.NetworkPolicy
		wantPresent bool
	}{
		{
			name:        "a policy the instance controls is removed",
			existing:    controlledPolicy,
			wantPresent: false,
		},
		{
			name: "a policy a user wrote under the same name survives",
			existing: func(owner *valkeyv1alpha1.ValkeyStandalone) *networkingv1.NetworkPolicy {
				return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
					Name: valkey.NetworkPolicyName(owner.Name), Namespace: owner.Namespace,
				}}
			},
			wantPresent: true,
		},
		{
			name: "a policy controlled by another owner survives",
			existing: func(owner *valkeyv1alpha1.ValkeyStandalone) *networkingv1.NetworkPolicy {
				other := controlledPolicy(owner)
				other.OwnerReferences[0].UID = "someone-else"
				return other
			},
			wantPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner := networkPolicyOwner()
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tt.existing(owner)).Build()
			in := newInstance(owner, valkey.TopologyStandalone, owner.Spec.ValkeyCommonSpec, 1)

			if err := reconcileNetworkPolicy(context.Background(), c, scheme.Scheme, in); err != nil {
				t.Fatalf("reconcileNetworkPolicy: %v", err)
			}

			err := c.Get(context.Background(),
				client.ObjectKey{Namespace: "data", Name: valkey.NetworkPolicyName("cache")},
				&networkingv1.NetworkPolicy{})
			if present := err == nil; present != tt.wantPresent {
				t.Errorf("policy present = %v (err %v), want %v", present, err, tt.wantPresent)
			}
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("get: %v", err)
			}
		})
	}
}

func TestReconcileNetworkPolicyRefusesToApplyOverAForeignPolicy(t *testing.T) {
	owner := networkPolicyOwner()
	owner.Spec.NetworkPolicy = valkeyv1alpha1.NetworkPolicySpec{
		Enabled:  true,
		Operator: &networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}},
	}
	foreign := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: valkey.NetworkPolicyName("cache"), Namespace: "data",
	}}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(foreign).Build()
	in := newInstance(owner, valkey.TopologyStandalone, owner.Spec.ValkeyCommonSpec, 1)

	err := reconcileNetworkPolicy(context.Background(), c, scheme.Scheme, in)
	if !errors.Is(err, errInvalidSpec) {
		t.Fatalf("err = %v, want errInvalidSpec", err)
	}
}

func TestValidateSpecRequiresTheOperatorPeer(t *testing.T) {
	spec := valkeyv1alpha1.ValkeyCommonSpec{Version: "9.1"}

	spec.NetworkPolicy.Enabled = true
	if err := validateSpec(spec); !errors.Is(err, errInvalidSpec) {
		t.Errorf("enabled without an operator peer: err = %v, want errInvalidSpec", err)
	}

	spec.NetworkPolicy.Operator = &networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	if err := validateSpec(spec); err != nil {
		t.Errorf("enabled with an operator peer: err = %v, want nil", err)
	}

	spec.NetworkPolicy = valkeyv1alpha1.NetworkPolicySpec{}
	if err := validateSpec(spec); err != nil {
		t.Errorf("disabled: err = %v, want nil", err)
	}
}
