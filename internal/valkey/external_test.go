// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"slices"
	"strings"
	"testing"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func TestCertificateRequiresAnIssuer(t *testing.T) {
	spec := valkeyv1alpha1.TLSSpec{Enabled: true}
	if _, err := Certificate("cache", "data", TopologySentinel, spec, nil); err == nil {
		t.Error("expected an error without an issuerRef")
	}
}

func TestCertificateRequestsClientAuthAsWell(t *testing.T) {
	// A replica is a client of its primary, and in cluster mode every node is a client of every
	// other over the bus. A server only certificate breaks both the moment TLS is on.
	spec := valkeyv1alpha1.TLSSpec{
		Enabled:   true,
		IssuerRef: &valkeyv1alpha1.IssuerReference{Name: "ca-issuer"},
	}

	cert, err := Certificate("cache", "data", TopologySentinel, spec, nil)
	if err != nil {
		t.Fatalf("Certificate() unexpected error: %v", err)
	}

	for _, want := range []cmapi.KeyUsage{cmapi.UsageServerAuth, cmapi.UsageClientAuth} {
		if !slices.Contains(cert.Spec.Usages, want) {
			t.Errorf("usages = %v, want %q included", cert.Spec.Usages, want)
		}
	}
}

func TestCertificateIssuerRef(t *testing.T) {
	tests := []struct {
		name     string
		ref      valkeyv1alpha1.IssuerReference
		wantKind string
	}{
		{
			name:     "an empty kind defaults to Issuer",
			ref:      valkeyv1alpha1.IssuerReference{Name: "ca-issuer"},
			wantKind: "Issuer",
		},
		{
			name:     "a cluster issuer is passed through",
			ref:      valkeyv1alpha1.IssuerReference{Name: "ca-issuer", Kind: "ClusterIssuer"},
			wantKind: "ClusterIssuer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := valkeyv1alpha1.TLSSpec{Enabled: true, IssuerRef: &tt.ref}
			cert, err := Certificate("cache", "data", TopologyStandalone, spec, nil)
			if err != nil {
				t.Fatalf("Certificate() unexpected error: %v", err)
			}
			if cert.Spec.IssuerRef.Kind != tt.wantKind {
				t.Errorf("kind = %q, want %q", cert.Spec.IssuerRef.Kind, tt.wantKind)
			}
			if cert.Spec.IssuerRef.Group != "cert-manager.io" {
				t.Errorf("group = %q, want cert-manager.io", cert.Spec.IssuerRef.Group)
			}
			if cert.Spec.SecretName != TLSSecretName("cache") {
				t.Errorf("secretName = %q, want %q", cert.Spec.SecretName, TLSSecretName("cache"))
			}
		})
	}
}

func TestCertificateDNSNamesCoverPodsByWildcard(t *testing.T) {
	// Listing pods one by one would mean reissuing on every scale up, and until that happened
	// the new member would serve a name it has no certificate for.
	names := CertificateDNSNames("cache", "data", TopologySentinel)

	want := "*.cache-headless.data.svc.cluster.local"
	if !slices.Contains(names, want) {
		t.Errorf("names = %v, want %q included", names, want)
	}

	for _, name := range names {
		if strings.HasPrefix(name, "cache-0.") {
			t.Errorf("name %q pins a single pod, which breaks on a scale up", name)
		}
	}
}

func TestCertificateDNSNamesPerTopology(t *testing.T) {
	tests := []struct {
		topology    Topology
		wantNames   []string
		absentNames []string
	}{
		{
			topology: TopologySentinel,
			wantNames: []string{
				"cache",
				"cache.data.svc.cluster.local",
				"cache-sentinel.data.svc.cluster.local",
				"cache-replicas.data.svc.cluster.local",
			},
		},
		{
			topology:  TopologyStandalone,
			wantNames: []string{"cache.data.svc.cluster.local", "cache-replicas.data.svc.cluster.local"},
			// There are no sentinels, so a name for them would be a certificate for something
			// that does not exist.
			absentNames: []string{"cache-sentinel.data.svc.cluster.local"},
		},
		{
			topology:  TopologyCluster,
			wantNames: []string{"cache.data.svc.cluster.local"},
			// Cluster mode has no primary-only or replica-only Service.
			absentNames: []string{
				"cache-sentinel.data.svc.cluster.local",
				"cache-replicas.data.svc.cluster.local",
			},
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.topology), func(t *testing.T) {
			names := CertificateDNSNames("cache", "data", tt.topology)
			for _, want := range tt.wantNames {
				if !slices.Contains(names, want) {
					t.Errorf("names = %v, want %q included", names, want)
				}
			}
			for _, absent := range tt.absentNames {
				if slices.Contains(names, absent) {
					t.Errorf("names = %v, want %q absent", names, absent)
				}
			}
		})
	}
}

func TestServiceMonitorSelectsTheMetricsService(t *testing.T) {
	// Selecting the client Service would scrape the primary alone and silently miss every
	// replica.
	sm := ServiceMonitor("cache", "data", nil)

	want := MetricsServiceLabels("cache")
	for key, value := range want {
		if sm.Spec.Selector.MatchLabels[key] != value {
			t.Errorf("selector %q = %q, want %q", key, sm.Spec.Selector.MatchLabels[key], value)
		}
	}
	if sm.Spec.Selector.MatchLabels[LabelService] != "metrics" {
		t.Error("the ServiceMonitor does not pin the metrics Service")
	}

	if len(sm.Spec.Endpoints) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(sm.Spec.Endpoints))
	}
	if sm.Spec.Endpoints[0].Port != PortNameExporter {
		t.Errorf("port = %q, want %q", sm.Spec.Endpoints[0].Port, PortNameExporter)
	}
	if sm.Spec.Endpoints[0].Path != "/metrics" {
		t.Errorf("path = %q, want /metrics", sm.Spec.Endpoints[0].Path)
	}
}

func TestServiceMonitorCarriesPodIdentity(t *testing.T) {
	sm := ServiceMonitor("cache", "data", nil)
	for _, want := range []string{LabelInstance, LabelRole, LabelShard} {
		if !slices.Contains(sm.Spec.PodTargetLabels, want) {
			t.Errorf("podTargetLabels = %v, want %q included", sm.Spec.PodTargetLabels, want)
		}
	}
}

func TestMetricsServiceIsHeadlessAndExportsOnlyMetrics(t *testing.T) {
	// A ClusterIP would collapse the members into one endpoint, so the ServiceMonitor would
	// scrape whichever pod it happened to reach.
	svc := MetricsService("cache", "data", TopologySentinel, nil)

	if svc.Spec.ClusterIP != "None" {
		t.Errorf("ClusterIP = %q, want None", svc.Spec.ClusterIP)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Name != PortNameExporter {
		t.Errorf("ports = %+v, want the exporter port only", svc.Spec.Ports)
	}
	if svc.Spec.Ports[0].Port != int32(PortExporter) {
		t.Errorf("port = %d, want %d", svc.Spec.Ports[0].Port, PortExporter)
	}
	if svc.Labels[LabelService] != "metrics" {
		t.Error("the metrics Service is not labelled for the ServiceMonitor to find")
	}
	if svc.Spec.Selector[LabelComponent] != string(ComponentValkey) {
		t.Errorf("selector = %v, want the members", svc.Spec.Selector)
	}
}

func TestClientServicesDoNotExposeMetrics(t *testing.T) {
	// An application has no business reaching the metrics endpoint, and keeping it off the
	// client Services leaves that boundary where a NetworkPolicy can see it.
	for _, svc := range []struct {
		name  string
		ports []string
	}{
		{name: "client", ports: portNames(ClientService("cache", "data", TopologySentinel, false, nil))},
		{name: "headless", ports: portNames(HeadlessService("cache", "data", TopologySentinel, false, nil))},
		{name: "read", ports: portNames(ReadService("cache", "data", TopologySentinel, false, nil))},
	} {
		if slices.Contains(svc.ports, PortNameExporter) {
			t.Errorf("the %s Service exposes %q", svc.name, PortNameExporter)
		}
	}
}

func TestMetricsServiceNameDoesNotClash(t *testing.T) {
	names := []string{
		ClientServiceName("cache"),
		HeadlessServiceName("cache"),
		ReadServiceName("cache"),
		SentinelServiceName("cache"),
		MetricsServiceName("cache"),
	}

	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, clash := seen[name]; clash {
			t.Errorf("%q is used twice", name)
		}
		seen[name] = struct{}{}
	}
}
