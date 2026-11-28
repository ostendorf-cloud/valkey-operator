// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// ClusterDomain is the suffix in cluster DNS names. Fixed rather than configurable until someone
// actually runs a cluster that renamed it.
const ClusterDomain = "cluster.local"

// Certificate asks cert-manager for the serving certificate of an instance.
//
// Both usages are requested on purpose. A replica is a client of its primary, and in cluster mode
// every node is a client of every other over the bus, so a server only certificate would make
// replication and the bus fail the moment TLS is on.
func Certificate(instance, namespace string, topology Topology, spec valkeyv1alpha1.TLSSpec, labels map[string]string) (*cmapi.Certificate, error) {
	if spec.IssuerRef == nil {
		return nil, fmt.Errorf("certificate for %s: no issuerRef, nothing to request", instance)
	}

	kind := spec.IssuerRef.Kind
	if kind == "" {
		kind = "Issuer"
	}

	return &cmapi.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      TLSSecretName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: cmapi.CertificateSpec{
			SecretName: TLSSecretName(instance),
			CommonName: ClientServiceName(instance),
			DNSNames:   CertificateDNSNames(instance, namespace, topology),
			IssuerRef: cmmeta.IssuerReference{
				Name:  spec.IssuerRef.Name,
				Kind:  kind,
				Group: "cert-manager.io",
			},
			Usages: []cmapi.KeyUsage{
				cmapi.UsageServerAuth,
				cmapi.UsageClientAuth,
			},
		},
	}, nil
}

// CertificateDNSNames are every name a client or a peer reaches an instance by.
//
// The headless entry is a wildcard because members are addressed individually by pod name, and
// the set of pods changes with the replica count. Listing them one by one would mean reissuing the
// certificate on every scale up, and a scaled up member would serve a name it has no certificate
// for until that happened.
func CertificateDNSNames(instance, namespace string, topology Topology) []string {
	client := ClientServiceName(instance)
	headless := HeadlessServiceName(instance)

	names := []string{
		client,
		fmt.Sprintf("%s.%s", client, namespace),
		fmt.Sprintf("%s.%s.svc", client, namespace),
		fmt.Sprintf("%s.%s.svc.%s", client, namespace, ClusterDomain),
		fmt.Sprintf("%s.%s.svc.%s", headless, namespace, ClusterDomain),
		fmt.Sprintf("*.%s.%s.svc.%s", headless, namespace, ClusterDomain),
	}

	if topology == TopologySentinel {
		sentinel := SentinelServiceName(instance)
		names = append(names,
			fmt.Sprintf("%s.%s.svc.%s", sentinel, namespace, ClusterDomain),
			fmt.Sprintf("*.%s.%s.svc.%s", sentinel, namespace, ClusterDomain),
		)
	}

	if topology != TopologyCluster {
		read := ReadServiceName(instance)
		names = append(names, fmt.Sprintf("%s.%s.svc.%s", read, namespace, ClusterDomain))
	}

	return names
}

// ServiceMonitor tells the Prometheus operator to scrape the exporter sidecars.
//
// It selects the dedicated metrics Service, which resolves to every member. Scraping through the
// client Service would be wrong: that one resolves to the primary alone, so the series of every
// replica would be missing without anything looking broken.
func ServiceMonitor(instance, namespace string, labels map[string]string) *monitoringv1.ServiceMonitor {
	return &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			Selector: metav1.LabelSelector{
				MatchLabels: MetricsServiceLabels(instance),
			},
			NamespaceSelector: monitoringv1.NamespaceSelector{
				MatchNames: []string{namespace},
			},
			// The pod labels carry the member identity, so a series belongs to one member
			// rather than to the Service as a whole.
			PodTargetLabels: []string{LabelInstance, LabelComponent, LabelRole, LabelShard},
			Endpoints: []monitoringv1.Endpoint{{
				Port:     PortNameExporter,
				Path:     "/metrics",
				Interval: monitoringv1.Duration("30s"),
			}},
		},
	}
}
