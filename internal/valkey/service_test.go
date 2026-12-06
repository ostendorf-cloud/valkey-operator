// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func portNames(svc *corev1.Service) []string {
	names := make([]string, 0, len(svc.Spec.Ports))
	for _, port := range svc.Spec.Ports {
		names = append(names, port.Name)
	}
	return names
}

func hasPort(svc *corev1.Service, name string) bool {
	for _, port := range svc.Spec.Ports {
		if port.Name == name {
			return true
		}
	}
	return false
}

func TestHeadlessServicePublishesNotReadyAddresses(t *testing.T) {
	// A replica resolves its primary before either is ready, and a fresh cluster node has to be
	// met before it serves a slot. Without this the instance waits on itself forever.
	svc := HeadlessService("cache", "data", TopologySentinel, false, nil)

	if !svc.Spec.PublishNotReadyAddresses {
		t.Error("PublishNotReadyAddresses = false, want true")
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("ClusterIP = %q, want %q", svc.Spec.ClusterIP, corev1.ClusterIPNone)
	}
	if svc.Name != HeadlessServiceName("cache") {
		t.Errorf("Name = %q, want %q", svc.Name, HeadlessServiceName("cache"))
	}
}

func TestHeadlessServiceClusterBus(t *testing.T) {
	tests := []struct {
		topology Topology
		wantBus  bool
	}{
		{topology: TopologyCluster, wantBus: true},
		{topology: TopologySentinel, wantBus: false},
		{topology: TopologyStandalone, wantBus: false},
	}

	for _, tt := range tests {
		t.Run(string(tt.topology), func(t *testing.T) {
			svc := HeadlessService("cache", "data", tt.topology, false, nil)
			if got := hasPort(svc, PortNameBus); got != tt.wantBus {
				t.Errorf("cluster bus port present = %v, want %v (ports: %v)", got, tt.wantBus, portNames(svc))
			}
		})
	}
}

func TestHeadlessServiceClusterBusPortNumber(t *testing.T) {
	// With tls-cluster the bus is the TLS port plus 10000.
	tests := []struct {
		name string
		tls  bool
		want int32
	}{
		{name: "plain", want: 16379},
		{name: "tls", tls: true, want: 16380},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := HeadlessService("cache", "data", TopologyCluster, tt.tls, nil)
			for _, port := range svc.Spec.Ports {
				if port.Name == PortNameBus {
					if port.Port != tt.want || port.TargetPort.IntValue() != int(tt.want) {
						t.Errorf("cluster bus port = %d target %v, want %d", port.Port, port.TargetPort, tt.want)
					}
					return
				}
			}
			t.Fatal("no cluster bus port")
		})
	}
}

func TestClientServiceSelectsThePrimaryOutsideClusterMode(t *testing.T) {
	// Selecting every member would send writes to replicas, which reject them.
	for _, topology := range []Topology{TopologyStandalone, TopologySentinel} {
		t.Run(string(topology), func(t *testing.T) {
			svc := ClientService("cache", "data", topology, false, nil)
			if svc.Spec.Selector[LabelRole] != string(RolePrimary) {
				t.Errorf("role selector = %q, want %q", svc.Spec.Selector[LabelRole], RolePrimary)
			}
		})
	}
}

func TestClientServiceSelectsEveryMemberInClusterMode(t *testing.T) {
	// A cluster aware client discovers the topology itself and has to reach any node.
	svc := ClientService("cache", "data", TopologyCluster, false, nil)
	if _, ok := svc.Spec.Selector[LabelRole]; ok {
		t.Errorf("selector = %v, want no role restriction in cluster mode", svc.Spec.Selector)
	}
}

func TestClientServiceKeepsThePlainName(t *testing.T) {
	svc := ClientService("cache", "data", TopologySentinel, false, nil)
	if svc.Name != "cache" {
		t.Errorf("Name = %q, want %q", svc.Name, "cache")
	}
}

func TestReadServiceSelectsReplicas(t *testing.T) {
	svc := ReadService("cache", "data", TopologySentinel, false, nil)
	if svc.Spec.Selector[LabelRole] != string(RoleReplica) {
		t.Errorf("role selector = %q, want %q", svc.Spec.Selector[LabelRole], RoleReplica)
	}
	if svc.Name == ClientServiceName("cache") {
		t.Error("the read Service must not share the client Service name")
	}
}

func TestServiceTLSPorts(t *testing.T) {
	tests := []struct {
		name    string
		svc     *corev1.Service
		wantTLS bool
	}{
		{
			name:    "headless without tls",
			svc:     HeadlessService("cache", "data", TopologySentinel, false, nil),
			wantTLS: false,
		},
		{
			name:    "headless with tls",
			svc:     HeadlessService("cache", "data", TopologySentinel, true, nil),
			wantTLS: true,
		},
		{
			name:    "client with tls",
			svc:     ClientService("cache", "data", TopologySentinel, true, nil),
			wantTLS: true,
		},
		{
			name:    "read with tls",
			svc:     ReadService("cache", "data", TopologySentinel, true, nil),
			wantTLS: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasPort(tt.svc, PortNameClientTLS); got != tt.wantTLS {
				t.Errorf("tls port present = %v, want %v (ports: %v)", got, tt.wantTLS, portNames(tt.svc))
			}
			// The plain port stays, so a client that cannot do TLS yet keeps working.
			if !hasPort(tt.svc, PortNameClient) {
				t.Errorf("plain port missing (ports: %v)", portNames(tt.svc))
			}
		})
	}
}

func TestSentinelService(t *testing.T) {
	svc := SentinelService("cache", "data", false, nil)

	if svc.Spec.Selector[LabelComponent] != string(ComponentSentinel) {
		t.Errorf("component selector = %q, want %q", svc.Spec.Selector[LabelComponent], ComponentSentinel)
	}
	if !svc.Spec.PublishNotReadyAddresses {
		t.Error("PublishNotReadyAddresses = false, want true so sentinels can find each other")
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Errorf("clusterIP = %q, want headless so every sentinel has its own name", svc.Spec.ClusterIP)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != int32(PortSentinel) {
		t.Errorf("ports = %+v, want the sentinel port only", svc.Spec.Ports)
	}
}

func TestSentinelServiceTLSPort(t *testing.T) {
	svc := SentinelService("cache", "data", true, nil)
	if svc.Spec.Ports[0].Port != int32(PortSentinelTLS) {
		t.Errorf("port = %d, want %d", svc.Spec.Ports[0].Port, PortSentinelTLS)
	}
}

func TestPodRoleLabelsKeepExistingLabels(t *testing.T) {
	// The reconciler patches the role onto a pod that already carries the StatefulSet labels.
	// Dropping them would detach the pod from its Services.
	existing := map[string]string{
		LabelName:     appName,
		LabelInstance: "cache",
		"team":        "platform",
	}

	got := PodRoleLabels(RolePrimary, existing)

	if got[LabelRole] != string(RolePrimary) {
		t.Errorf("role = %q, want %q", got[LabelRole], RolePrimary)
	}
	for key, value := range existing {
		if got[key] != value {
			t.Errorf("label %q = %q, want %q", key, got[key], value)
		}
	}
}

func TestPodRoleLabelsDoesNotMutateItsInput(t *testing.T) {
	existing := map[string]string{"team": "platform"}
	_ = PodRoleLabels(RoleReplica, existing)
	if _, ok := existing[LabelRole]; ok {
		t.Error("PodRoleLabels mutated the map it was given")
	}
}

func TestServiceNamesDoNotClash(t *testing.T) {
	names := map[string]string{
		"client":   ClientService("cache", "data", TopologySentinel, false, nil).Name,
		"headless": HeadlessService("cache", "data", TopologySentinel, false, nil).Name,
		"read":     ReadService("cache", "data", TopologySentinel, false, nil).Name,
		"sentinel": SentinelService("cache", "data", false, nil).Name,
	}

	seen := make(map[string]string, len(names))
	for purpose, name := range names {
		if other, clash := seen[name]; clash {
			t.Errorf("%s and %s both resolve to %q", purpose, other, name)
		}
		seen[name] = purpose
	}
}
