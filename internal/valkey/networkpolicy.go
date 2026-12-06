// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// OperatorAppName is the app.kubernetes.io/name value the operator pods carry. A NetworkPolicy
// admits them by it unless the spec names another selector.
const OperatorAppName = "valkey-operator"

// NetworkPolicyName is the policy limiting ingress to the pods of an instance.
func NetworkPolicyName(instance string) string { return instance }

// NetworkPolicy limits ingress to every pod of an instance, members, sentinels and backup jobs
// alike. It restricts ingress only.
//
// Which peer reaches which port:
//   - The client ports take the listed clients, the operator and the members. Replication and the
//     sentinels' monitoring connections run over the client port, so the members need it. The
//     backup job pods carry the instance labels and are therefore members for this purpose.
//   - The cluster bus takes the members alone. The bus has no authentication without TLS.
//   - The sentinel port takes the members, the listed clients and the operator.
//   - The exporter port takes the monitoring namespace selector alone.
//
// The ports mirror the Services: both client ports with TLS, the TLS sentinel port with TLS, and
// the bus port Valkey derives from the client port in use.
func NetworkPolicy(
	instance, namespace string, topology Topology, tls, metrics bool,
	spec valkeyv1alpha1.NetworkPolicySpec, labels map[string]string,
) *networkingv1.NetworkPolicy {
	members := memberPeer(instance)
	clients := spec.Clients
	operator := operatorPeer(spec.Operator)

	// Every rule below names its peers, so none of them can be the empty "from" that admits all.
	clientPeers := []networkingv1.NetworkPolicyPeer{members, operator}
	clientPeers = append(clientPeers, copyPeers(clients)...)

	clientPorts := []networkingv1.NetworkPolicyPort{policyPort(PortClient)}
	if tls {
		clientPorts = append(clientPorts, policyPort(PortClientTLS))
	}
	rules := []networkingv1.NetworkPolicyIngressRule{{Ports: clientPorts, From: clientPeers}}

	switch topology {
	case TopologyCluster:
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			Ports: []networkingv1.NetworkPolicyPort{policyPort(int(MemberBusPort(tls)))},
			From:  []networkingv1.NetworkPolicyPeer{members},
		})
	case TopologySentinel:
		port := PortSentinel
		if tls {
			port = PortSentinelTLS
		}
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			Ports: []networkingv1.NetworkPolicyPort{policyPort(port)},
			From:  clientPeers,
		})
	case TopologyStandalone:
		// Only the client ports.
	}

	if metrics && spec.MonitoringNamespaceSelector != nil {
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			Ports: []networkingv1.NetworkPolicyPort{policyPort(PortExporter)},
			From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: spec.MonitoringNamespaceSelector.DeepCopy(),
			}},
		})
	}

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      NetworkPolicyName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: instancePodLabels(instance)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     rules,
		},
	}
}

// instancePodLabels match every pod of an instance whatever its component or topology.
func instancePodLabels(instance string) map[string]string {
	return map[string]string{
		LabelName:      appName,
		LabelInstance:  instance,
		LabelManagedBy: managedBy,
	}
}

// memberPeer is every pod of the instance in the policy's own namespace.
func memberPeer(instance string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: instancePodLabels(instance)},
	}
}

// operatorPeer is the selector given, or the operator's own pods in any namespace.
func operatorPeer(given *networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicyPeer {
	if given != nil {
		return *given.DeepCopy()
	}
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{LabelName: OperatorAppName},
		},
	}
}

func copyPeers(peers []networkingv1.NetworkPolicyPeer) []networkingv1.NetworkPolicyPeer {
	out := make([]networkingv1.NetworkPolicyPeer, len(peers))
	for i := range peers {
		out[i] = *peers[i].DeepCopy()
	}
	return out
}

func policyPort(port int) networkingv1.NetworkPolicyPort {
	protocol := corev1.ProtocolTCP
	value := intstr.FromInt(port)
	return networkingv1.NetworkPolicyPort{Protocol: &protocol, Port: &value}
}
