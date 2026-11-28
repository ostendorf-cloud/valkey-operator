// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func triggerInstance() instance {
	return instance{
		Name:      "cache",
		Namespace: "data",
		Topology:  valkey.TopologyStandalone,
	}
}

func TestChangeTriggerIsDerivedFromTheSecretVersion(t *testing.T) {
	t.Parallel()

	base := credentials{Password: "one", SecretName: "cache-auth", Version: "10"}

	tests := []struct {
		name  string
		other credentials
		same  bool
	}{
		{
			name:  "the same version is the same trigger",
			other: credentials{Password: "one", SecretName: "cache-auth", Version: "10"},
			same:  true,
		},
		{
			name:  "the stored value is not an input",
			other: credentials{Password: "two", SecretName: "cache-auth", Version: "10"},
			same:  true,
		},
		{
			name:  "a new version of the secret is a new trigger",
			other: credentials{Password: "one", SecretName: "cache-auth", Version: "11"},
			same:  false,
		},
		{
			name:  "another secret is a new trigger",
			other: credentials{Password: "one", SecretName: "mine", Version: "10"},
			same:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, want := renderMemberConfig(triggerInstance(), base)
			_, got := renderMemberConfig(triggerInstance(), tt.other)
			if (got == want) != tt.same {
				t.Errorf("trigger equal = %v, want %v", got == want, tt.same)
			}
		})
	}
}

func TestChangeTriggerFollowsTheConfiguration(t *testing.T) {
	t.Parallel()

	creds := credentials{SecretName: "cache-auth", Version: "10"}

	plain := triggerInstance()
	changed := triggerInstance()
	changed.Spec = valkeyv1alpha1.ValkeyCommonSpec{Config: map[string]string{"hz": "20"}}

	_, before := renderMemberConfig(plain, creds)
	_, after := renderMemberConfig(changed, creds)
	if before == after {
		t.Error("a configuration change left the trigger as it was")
	}
}

func TestRenderedConfigStillCarriesTheStoredValue(t *testing.T) {
	t.Parallel()

	rendered, _ := renderMemberConfig(triggerInstance(), credentials{Password: "stored-value"})
	if !strings.Contains(rendered, "stored-value") {
		t.Error("the rendered configuration lost the stored value")
	}
}

func TestResolveAuthReportsTheSecretVersion(t *testing.T) {
	t.Parallel()

	t.Run("a referenced secret", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: "data", ResourceVersion: "42"},
			Data:       map[string][]byte{"password": []byte("from-the-user")},
		}).Build()

		spec := valkeyv1alpha1.AuthSpec{Enabled: true, SecretRef: &corev1.LocalObjectReference{Name: "mine"}}
		creds, err := resolveAuth(context.Background(), c, scheme, authOwner(), spec, nil)
		if err != nil {
			t.Fatalf("resolveAuth() unexpected error: %v", err)
		}
		if creds.Version != "42" {
			t.Errorf("Version = %q, want %q", creds.Version, "42")
		}
	})

	t.Run("a generated secret on the first and the second pass", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		spec := valkeyv1alpha1.AuthSpec{Enabled: true}

		first, err := resolveAuth(context.Background(), c, scheme, authOwner(), spec, nil)
		if err != nil {
			t.Fatalf("first resolveAuth() unexpected error: %v", err)
		}
		second, err := resolveAuth(context.Background(), c, scheme, authOwner(), spec, nil)
		if err != nil {
			t.Fatalf("second resolveAuth() unexpected error: %v", err)
		}
		if first.Version == "" {
			t.Error("the first pass reported no version")
		}
		if second.Version != first.Version {
			t.Errorf("Version = %q on the second pass, want %q as on the first", second.Version, first.Version)
		}
	})
}
