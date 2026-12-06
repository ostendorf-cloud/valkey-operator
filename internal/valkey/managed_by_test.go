// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// The manager caches only Secrets labelled managed-by valkey-operator. A Secret a builder returns
// without the label would be written and then never seen by the Owns watch.
func TestEverySecretBuilderCarriesTheManagedByLabel(t *testing.T) {
	standalone := ObjectLabels("cache", TopologyStandalone, ComponentValkey, "9.0", nil)
	sentinel := ObjectLabels("cache", TopologySentinel, ComponentSentinel, "9.0", nil)

	tests := map[string]*corev1.Secret{
		"auth":            AuthSecret("cache", "data", "password", "pw", standalone),
		"config":          ConfigSecret("cache", "data", "port 6379", standalone),
		"sentinel config": SentinelConfigSecret("cache", "data", "port 26379", sentinel),
	}

	for name, secret := range tests {
		t.Run(name, func(t *testing.T) {
			if got := secret.Labels[LabelManagedBy]; got != ManagedByValue {
				t.Errorf("%s = %q, want %q", LabelManagedBy, got, ManagedByValue)
			}
		})
	}
}
