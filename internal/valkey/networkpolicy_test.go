// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"reflect"
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func clientPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}},
	}
}

// operatorGiven is an operator peer as a spec carries it: its pods in its own namespace.
func operatorGiven() *networkingv1.NetworkPolicyPeer {
	return &networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "valkey-system"}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{LabelName: "valkey-operator"}},
	}
}

func monitoringSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "monitoring"}}
}

// rulePorts lists the ports of each rule, in order.
func rulePorts(policy *networkingv1.NetworkPolicy) [][]int {
	out := make([][]int, 0, len(policy.Spec.Ingress))
	for _, rule := range policy.Spec.Ingress {
		ports := make([]int, 0, len(rule.Ports))
		for _, port := range rule.Ports {
			ports = append(ports, port.Port.IntValue())
		}
		out = append(out, ports)
	}
	return out
}

func ruleFor(t *testing.T, policy *networkingv1.NetworkPolicy, port int) networkingv1.NetworkPolicyIngressRule {
	t.Helper()
	for _, rule := range policy.Spec.Ingress {
		if slices.ContainsFunc(rule.Ports, func(p networkingv1.NetworkPolicyPort) bool { return p.Port.IntValue() == port }) {
			return rule
		}
	}
	t.Fatalf("no rule for port %d (rules: %v)", port, rulePorts(policy))
	return networkingv1.NetworkPolicyIngressRule{}
}

func TestNetworkPolicyPortsPerTopology(t *testing.T) {
	tests := []struct {
		name     string
		topology Topology
		tls      bool
		metrics  bool
		want     [][]int
	}{
		{"standalone", TopologyStandalone, false, false, [][]int{{PortClient}}},
		{
			"standalone tls metrics", TopologyStandalone, true, true,
			[][]int{{PortClient, PortClientTLS}, {PortExporter}},
		},
		{"sentinel", TopologySentinel, false, false, [][]int{{PortClient}, {PortSentinel}}},
		{
			"sentinel tls", TopologySentinel, true, false,
			[][]int{{PortClient, PortClientTLS}, {PortSentinelTLS}},
		},
		{
			"cluster", TopologyCluster, false, true,
			[][]int{{PortClient}, {int(MemberBusPort(false))}, {PortExporter}},
		},
		{
			"cluster tls", TopologyCluster, true, false,
			[][]int{{PortClient, PortClientTLS}, {int(MemberBusPort(true))}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := valkeyv1alpha1.NetworkPolicySpec{
				Enabled:                     true,
				Clients:                     []networkingv1.NetworkPolicyPeer{clientPeer()},
				MonitoringNamespaceSelector: monitoringSelector(),
			}
			policy := NetworkPolicy("cache", "data", tt.topology, tt.tls, tt.metrics, spec, nil)

			if got := rulePorts(policy); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rule ports = %v, want %v", got, tt.want)
			}
			if policy.Name != NetworkPolicyName("cache") || policy.Namespace != "data" {
				t.Errorf("identity = %s/%s", policy.Namespace, policy.Name)
			}
			if !reflect.DeepEqual(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
				t.Errorf("PolicyTypes = %v, want [Ingress]", policy.Spec.PolicyTypes)
			}
			for _, rule := range policy.Spec.Ingress {
				if len(rule.From) == 0 {
					t.Errorf("rule for %v has no peers, which admits everyone", rule.Ports)
				}
			}
		})
	}
}

func TestNetworkPolicyPeers(t *testing.T) {
	spec := valkeyv1alpha1.NetworkPolicySpec{
		Enabled:                     true,
		Clients:                     []networkingv1.NetworkPolicyPeer{clientPeer()},
		Operator:                    operatorGiven(),
		MonitoringNamespaceSelector: monitoringSelector(),
	}
	members := memberPeer("cache")
	operator := *operatorGiven()

	t.Run("client ports take clients, operator and members", func(t *testing.T) {
		policy := NetworkPolicy("cache", "data", TopologySentinel, false, true, spec, nil)
		want := []networkingv1.NetworkPolicyPeer{members, operator, clientPeer()}
		if got := ruleFor(t, policy, PortClient).From; !reflect.DeepEqual(got, want) {
			t.Errorf("client peers = %+v, want %+v", got, want)
		}
	})

	t.Run("sentinel port takes members, clients and operator", func(t *testing.T) {
		policy := NetworkPolicy("cache", "data", TopologySentinel, false, false, spec, nil)
		got := ruleFor(t, policy, PortSentinel).From
		for _, want := range []networkingv1.NetworkPolicyPeer{members, operator, clientPeer()} {
			if !slices.ContainsFunc(got, func(p networkingv1.NetworkPolicyPeer) bool { return reflect.DeepEqual(p, want) }) {
				t.Errorf("sentinel peers %+v lack %+v", got, want)
			}
		}
		if len(got) != 3 {
			t.Errorf("sentinel peers = %d, want 3", len(got))
		}
	})

	t.Run("cluster bus takes members alone", func(t *testing.T) {
		policy := NetworkPolicy("cache", "data", TopologyCluster, false, false, spec, nil)
		want := []networkingv1.NetworkPolicyPeer{members}
		if got := ruleFor(t, policy, int(MemberBusPort(false))).From; !reflect.DeepEqual(got, want) {
			t.Errorf("bus peers = %+v, want %+v", got, want)
		}
	})

	t.Run("exporter takes the monitoring namespace alone", func(t *testing.T) {
		policy := NetworkPolicy("cache", "data", TopologyStandalone, false, true, spec, nil)
		want := []networkingv1.NetworkPolicyPeer{{NamespaceSelector: monitoringSelector()}}
		if got := ruleFor(t, policy, PortExporter).From; !reflect.DeepEqual(got, want) {
			t.Errorf("exporter peers = %+v, want %+v", got, want)
		}
	})

	t.Run("no exporter rule without metrics or a selector", func(t *testing.T) {
		withoutMetrics := NetworkPolicy("cache", "data", TopologyStandalone, false, false, spec, nil)
		noSelector := spec
		noSelector.MonitoringNamespaceSelector = nil
		withoutSelector := NetworkPolicy("cache", "data", TopologyStandalone, false, true, noSelector, nil)
		for _, policy := range []*networkingv1.NetworkPolicy{withoutMetrics, withoutSelector} {
			if got := rulePorts(policy); !reflect.DeepEqual(got, [][]int{{PortClient}}) {
				t.Errorf("rule ports = %v, want only the client port", got)
			}
		}
	})

	t.Run("the operator peer is namespace scoped as given", func(t *testing.T) {
		policy := NetworkPolicy("cache", "data", TopologyStandalone, false, false, spec, nil)
		var found bool
		for _, peer := range ruleFor(t, policy, PortClient).From {
			if peer.PodSelector != nil && peer.PodSelector.MatchLabels[LabelName] == "valkey-operator" {
				found = true
				if peer.NamespaceSelector == nil || len(peer.NamespaceSelector.MatchLabels) == 0 {
					t.Errorf("operator peer %+v is not limited to a namespace", peer)
				}
			}
		}
		if !found {
			t.Error("operator peer missing from the client rule")
		}
	})

	t.Run("no operator peer is never widened to a default", func(t *testing.T) {
		without := spec
		without.Operator = nil
		for _, topology := range []Topology{TopologyStandalone, TopologySentinel} {
			policy := NetworkPolicy("cache", "data", topology, false, false, without, nil)
			want := []networkingv1.NetworkPolicyPeer{members, clientPeer()}
			if got := ruleFor(t, policy, PortClient).From; !reflect.DeepEqual(got, want) {
				t.Errorf("%s client peers = %+v, want %+v", topology, got, want)
			}
		}
	})

	t.Run("the policy name differs from the instance name", func(t *testing.T) {
		if NetworkPolicyName("cache") == "cache" {
			t.Error("policy name equals the instance name, a user policy of that name would collide")
		}
	})

	t.Run("no listed clients leaves members and operator", func(t *testing.T) {
		none := spec
		none.Clients = nil
		policy := NetworkPolicy("cache", "data", TopologyStandalone, false, false, none, nil)
		if got := ruleFor(t, policy, PortClient).From; len(got) != 2 {
			t.Errorf("client peers = %+v, want members and operator", got)
		}
	})
}

func TestNetworkPolicySelectsEveryPodOfTheInstance(t *testing.T) {
	policy := NetworkPolicy("cache", "data", TopologySentinel, false, false,
		valkeyv1alpha1.NetworkPolicySpec{Enabled: true}, nil)

	// Members and sentinels differ in component and topology only, so neither label may be in
	// the selector.
	for _, labels := range []map[string]string{
		SelectorLabels("cache", TopologySentinel, ComponentValkey),
		SelectorLabels("cache", TopologySentinel, ComponentSentinel),
	} {
		for key, want := range policy.Spec.PodSelector.MatchLabels {
			if labels[key] != want {
				t.Errorf("selector %s=%s does not match pod labels %v", key, want, labels)
			}
		}
	}
	if _, ok := policy.Spec.PodSelector.MatchLabels[LabelComponent]; ok {
		t.Error("selector pins the component")
	}
}

func TestNetworkPolicyIsDeterministic(t *testing.T) {
	// A second pass applies the same object, so the server has nothing to write.
	spec := valkeyv1alpha1.NetworkPolicySpec{
		Enabled:                     true,
		Clients:                     []networkingv1.NetworkPolicyPeer{clientPeer()},
		MonitoringNamespaceSelector: monitoringSelector(),
	}
	for _, topology := range []Topology{TopologyStandalone, TopologySentinel, TopologyCluster} {
		first := NetworkPolicy("cache", "data", topology, true, true, spec, nil)
		second := NetworkPolicy("cache", "data", topology, true, true, spec, nil)
		if !reflect.DeepEqual(first, second) {
			t.Errorf("%s: two builds differ", topology)
		}
	}
}

func TestNetworkPolicyDoesNotAliasTheSpec(t *testing.T) {
	spec := valkeyv1alpha1.NetworkPolicySpec{
		Enabled:  true,
		Clients:  []networkingv1.NetworkPolicyPeer{clientPeer()},
		Operator: operatorGiven(),
	}
	policy := NetworkPolicy("cache", "data", TopologyStandalone, false, false, spec, nil)
	policy.Spec.Ingress[0].From[2].PodSelector.MatchLabels["app"] = "changed"
	if spec.Clients[0].PodSelector.MatchLabels["app"] != "shop" {
		t.Error("mutating the policy changed the spec")
	}
}
