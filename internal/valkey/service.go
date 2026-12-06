// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"maps"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Port names. A Service port name is part of the API a ServiceMonitor and a NetworkPolicy refer
// to, so these are fixed.
const (
	PortNameClient     = "valkey"
	PortNameClientTLS  = "valkey-tls"
	PortNameBus        = "cluster-bus"
	PortNameSentinel   = "sentinel"
	PortNameExporter   = "metrics"
	ReplicaServiceName = "-replicas"
)

// ReadServiceName is the Service that load balances reads across the replicas.
func ReadServiceName(instance string) string { return instance + ReplicaServiceName }

// HeadlessService gives every member a stable DNS name.
//
// publishNotReadyAddresses is on deliberately. Replication and cluster formation address members
// by DNS before they are ready: a replica has to resolve its primary in order to start syncing,
// and a fresh cluster node has to be met before it can serve a slot. Without this the instance
// never reaches a state where it would become ready, so it would wait on itself.
func HeadlessService(instance, namespace string, topology Topology, tls bool, labels map[string]string) *corev1.Service {
	ports := []corev1.ServicePort{clientPort()}
	if tls {
		ports = append(ports, clientTLSPort())
	}
	if topology == TopologyCluster {
		ports = append(ports, corev1.ServicePort{
			Name:       PortNameBus,
			Port:       int32(MemberBusPort(tls)),
			TargetPort: intstr.FromInt(MemberBusPort(tls)),
			Protocol:   corev1.ProtocolTCP,
		})
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      HeadlessServiceName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector:                 SelectorLabels(instance, topology, ComponentValkey),
			Ports:                    ports,
		},
	}
}

// ClientService is what applications connect to.
//
// In standalone and sentinel mode it selects the primary alone, so a write cannot land on a
// replica and be rejected. The role label it selects on is maintained by the reconciler, which
// means a failover moves the endpoint without the Service being touched.
//
// In cluster mode it selects every member, because a cluster aware client discovers the topology
// itself and expects to be able to reach any node.
func ClientService(instance, namespace string, topology Topology, tls bool, labels map[string]string) *corev1.Service {
	selector := SelectorLabels(instance, topology, ComponentValkey)
	if topology != TopologyCluster {
		selector[LabelRole] = string(RolePrimary)
	}

	ports := []corev1.ServicePort{clientPort()}
	if tls {
		ports = append(ports, clientTLSPort())
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ClientServiceName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selector,
			Ports:    ports,
		},
	}
}

// ReadService load balances reads across the replicas. It is only worth creating when replicas
// exist; a read Service with no endpoint behind it is a connection refused waiting to happen, so
// the caller skips it at zero replicas.
func ReadService(instance, namespace string, topology Topology, tls bool, labels map[string]string) *corev1.Service {
	selector := SelectorLabels(instance, topology, ComponentValkey)
	selector[LabelRole] = string(RoleReplica)

	ports := []corev1.ServicePort{clientPort()}
	if tls {
		ports = append(ports, clientTLSPort())
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ReadServiceName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selector,
			Ports:    ports,
		},
	}
}

// SentinelService is what sentinel aware clients query for the current primary. Any sentinel can
// answer, so this selects all of them.
//
// Headless, and the governing Service of the sentinel StatefulSet, so every sentinel has a DNS name
// of its own. The operator asks each sentinel in turn: one answer from one arbitrary sentinel says
// nothing about the others, and a ClusterIP would hide which one answered. A sentinel aware client
// takes the list of addresses it resolves to, which is what it expects.
func SentinelService(instance, namespace string, tls bool, labels map[string]string) *corev1.Service {
	port := PortSentinel
	name := PortNameSentinel
	if tls {
		port = PortSentinelTLS
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SentinelServiceName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector:                 SelectorLabels(instance, TopologySentinel, ComponentSentinel),
			Ports: []corev1.ServicePort{{
				Name:       name,
				Port:       int32(port),
				TargetPort: intstr.FromInt(port),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// MetricsServiceName is the Service the ServiceMonitor scrapes.
func MetricsServiceName(instance string) string { return instance + "-metrics" }

// MetricsServiceLabels identify the metrics Service to a ServiceMonitor. The marker label exists
// because a ServiceMonitor selects Services by label, and the member Services would otherwise
// match the same set.
func MetricsServiceLabels(instance string) map[string]string {
	return map[string]string{
		LabelName:     appName,
		LabelInstance: instance,
		LabelService:  "metrics",
	}
}

// MetricsService resolves to every member and exposes the exporter port alone.
//
// Headless on purpose: the ServiceMonitor needs one target per member, and a ClusterIP would
// collapse them into a single endpoint that answers from whichever pod it picked.
//
// The client Services deliberately do not carry this port. An application has no business
// reaching the metrics endpoint, and leaving it off keeps that boundary where a NetworkPolicy can
// see it.
func MetricsService(instance, namespace string, topology Topology, labels map[string]string) *corev1.Service {
	objectLabels := make(map[string]string, len(labels)+3)
	maps.Copy(objectLabels, labels)
	maps.Copy(objectLabels, MetricsServiceLabels(instance))

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      MetricsServiceName(instance),
			Namespace: namespace,
			Labels:    objectLabels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  SelectorLabels(instance, topology, ComponentValkey),
			Ports: []corev1.ServicePort{{
				Name:       PortNameExporter,
				Port:       int32(PortExporter),
				TargetPort: intstr.FromInt(PortExporter),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// PodRoleLabels are the labels the reconciler puts on a member pod to record the role it actually
// has. extra carries the pod's existing labels so the patch does not drop them.
func PodRoleLabels(role Role, extra map[string]string) map[string]string {
	labels := make(map[string]string, len(extra)+1)
	maps.Copy(labels, extra)
	labels[LabelRole] = string(role)
	return labels
}

func clientPort() corev1.ServicePort {
	return corev1.ServicePort{
		Name:       PortNameClient,
		Port:       int32(PortClient),
		TargetPort: intstr.FromInt(PortClient),
		Protocol:   corev1.ProtocolTCP,
	}
}

func clientTLSPort() corev1.ServicePort {
	return corev1.ServicePort{
		Name:       PortNameClientTLS,
		Port:       int32(PortClientTLS),
		TargetPort: intstr.FromInt(PortClientTLS),
		Protocol:   corev1.ProtocolTCP,
	}
}
