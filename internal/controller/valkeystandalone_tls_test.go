// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"slices"
	"testing"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func TestStandalonePromoteDialsWithTheInstancesTLS(t *testing.T) {
	// With TLS on, every member only speaks TLS. A promote that dials without the client
	// configuration gets a handshake that never completes, so a standalone instance with TLS
	// could not fail over at all.
	cluster := newFakeCluster()
	cluster.set("cache-1", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))

	var dialed []dialOptions
	recording := func(opts dialOptions) (admin, error) {
		dialed = append(dialed, opts)
		return cluster.dialer()(opts)
	}

	instance := &valkeyv1alpha1.ValkeyStandalone{}
	instance.Name = "cache"
	instance.Namespace = "data"
	instance.Spec.TLS.Enabled = true

	clientTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	reconciler := &ValkeyStandaloneReconciler{Dialer: recording}

	if err := reconciler.promote(context.Background(), instance, credentials{TLS: clientTLS}, "cache-1"); err != nil {
		t.Fatalf("promote() error = %v", err)
	}

	if !slices.Equal(cluster.Promoted, []string{"cache-1"}) {
		t.Fatalf("Promoted = %v, want [cache-1]", cluster.Promoted)
	}
	if len(dialed) != 1 {
		t.Fatalf("dialed %d times, want 1", len(dialed))
	}
	if dialed[0].TLS != clientTLS {
		t.Error("promote dialled without the instance's TLS configuration")
	}
	if dialed[0].Port != valkey.PortClientTLS {
		t.Errorf("promote dialled port %d, want the TLS port %d", dialed[0].Port, valkey.PortClientTLS)
	}
}
