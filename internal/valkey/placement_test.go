// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func TestAffinity(t *testing.T) {
	tests := []struct {
		name         string
		spec         valkeyv1alpha1.PlacementSpec
		wantNil      bool
		wantRequired bool
		wantKey      string
	}{
		{
			name:         "required refuses to co-locate",
			spec:         valkeyv1alpha1.PlacementSpec{AntiAffinity: valkeyv1alpha1.AntiAffinityRequired},
			wantRequired: true,
			wantKey:      corev1.LabelHostname,
		},
		{
			name:    "preferred spreads where possible",
			spec:    valkeyv1alpha1.PlacementSpec{AntiAffinity: valkeyv1alpha1.AntiAffinityPreferred},
			wantKey: corev1.LabelHostname,
		},
		{
			name:    "none places no constraint",
			spec:    valkeyv1alpha1.PlacementSpec{AntiAffinity: valkeyv1alpha1.AntiAffinityNone},
			wantNil: true,
		},
		{
			name:    "an empty mode defaults to preferred rather than to nothing",
			spec:    valkeyv1alpha1.PlacementSpec{},
			wantKey: corev1.LabelHostname,
		},
		{
			name: "a zone key protects against a zone loss",
			spec: valkeyv1alpha1.PlacementSpec{
				AntiAffinity: valkeyv1alpha1.AntiAffinityRequired,
				TopologyKey:  corev1.LabelTopologyZone,
			},
			wantRequired: true,
			wantKey:      corev1.LabelTopologyZone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Affinity(tt.spec, "cache", TopologySentinel, ComponentValkey)

			if tt.wantNil {
				if got != nil {
					t.Fatalf("Affinity() = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.PodAntiAffinity == nil {
				t.Fatal("Affinity() = nil, want an anti affinity")
			}

			anti := got.PodAntiAffinity
			required := anti.RequiredDuringSchedulingIgnoredDuringExecution
			preferred := anti.PreferredDuringSchedulingIgnoredDuringExecution

			if tt.wantRequired {
				if len(required) != 1 || len(preferred) != 0 {
					t.Fatalf("want exactly one required term, got required=%d preferred=%d", len(required), len(preferred))
				}
				if required[0].TopologyKey != tt.wantKey {
					t.Errorf("topologyKey = %q, want %q", required[0].TopologyKey, tt.wantKey)
				}
				return
			}

			if len(preferred) != 1 || len(required) != 0 {
				t.Fatalf("want exactly one preferred term, got required=%d preferred=%d", len(required), len(preferred))
			}
			if preferred[0].PodAffinityTerm.TopologyKey != tt.wantKey {
				t.Errorf("topologyKey = %q, want %q", preferred[0].PodAffinityTerm.TopologyKey, tt.wantKey)
			}
		})
	}
}

func TestAffinitySelectsOnlyItsOwnComponent(t *testing.T) {
	// Keeping members apart from sentinels would be wrong: they are different workloads and may
	// share a node.
	got := Affinity(
		valkeyv1alpha1.PlacementSpec{AntiAffinity: valkeyv1alpha1.AntiAffinityRequired},
		"cache", TopologySentinel, ComponentSentinel,
	)

	selector := got.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector
	if selector.MatchLabels[LabelComponent] != string(ComponentSentinel) {
		t.Errorf("component selector = %q, want %q", selector.MatchLabels[LabelComponent], ComponentSentinel)
	}
	if selector.MatchLabels[LabelInstance] != "cache" {
		t.Errorf("instance selector = %q, want %q", selector.MatchLabels[LabelInstance], "cache")
	}
}

func TestDisruptionBudget(t *testing.T) {
	tests := []struct {
		name     string
		replicas int32
		wantNil  bool
	}{
		{
			// minAvailable or maxUnavailable on a single pod blocks every drain forever, so a
			// lone member gets no budget at all.
			name:     "a single member gets no budget",
			replicas: 1,
			wantNil:  true,
		},
		{
			name:     "zero members get no budget",
			replicas: 0,
			wantNil:  true,
		},
		{
			name:     "two members allow one eviction",
			replicas: 2,
		},
		{
			name:     "six members still allow only one at a time",
			replicas: 6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DisruptionBudget(tt.replicas, "cache", TopologyStandalone, ComponentValkey, nil)

			if tt.wantNil {
				if got != nil {
					t.Fatalf("DisruptionBudget() = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("DisruptionBudget() = nil, want a budget")
			}
			if got.Spec.MaxUnavailable == nil {
				t.Fatal("MaxUnavailable = nil, want 1")
			}
			if got.Spec.MaxUnavailable.IntValue() != 1 {
				t.Errorf("MaxUnavailable = %v, want 1", got.Spec.MaxUnavailable)
			}
			if got.Spec.MinAvailable != nil {
				t.Error("MinAvailable and MaxUnavailable must not both be set")
			}
		})
	}
}

func TestSentinelDisruptionBudgetProtectsTheQuorum(t *testing.T) {
	// Draining sentinels below the quorum means no failover can happen, which is worse than a
	// blocked drain.
	got := SentinelDisruptionBudget(3, 2, "cache", nil)
	if got == nil {
		t.Fatal("SentinelDisruptionBudget() = nil, want a budget")
	}
	if got.Spec.MinAvailable == nil {
		t.Fatal("MinAvailable = nil, want the quorum")
	}
	if got.Spec.MinAvailable.IntValue() != 2 {
		t.Errorf("MinAvailable = %v, want 2", got.Spec.MinAvailable)
	}
	if got.Spec.MaxUnavailable != nil {
		t.Error("MinAvailable and MaxUnavailable must not both be set")
	}
	if got.Name != SentinelName("cache") {
		t.Errorf("Name = %q, want %q", got.Name, SentinelName("cache"))
	}
}

func TestSentinelDisruptionBudgetSkippedForASingleSentinel(t *testing.T) {
	if got := SentinelDisruptionBudget(1, 1, "cache", nil); got != nil {
		t.Errorf("SentinelDisruptionBudget() = %+v, want nil", got)
	}
}

func TestDisruptionBudgetNamesDoNotClash(t *testing.T) {
	members := DisruptionBudget(3, "cache", TopologySentinel, ComponentValkey, nil)
	sentinels := SentinelDisruptionBudget(3, 2, "cache", nil)
	if members.Name == sentinels.Name {
		t.Errorf("both budgets are called %q, one would overwrite the other", members.Name)
	}
}

func TestTopologySpreadFillsInTheSelector(t *testing.T) {
	spec := valkeyv1alpha1.PlacementSpec{
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
			{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.DoNotSchedule},
		},
	}

	got := TopologySpread(spec, "cache", TopologyCluster, ComponentValkey)
	if len(got) != 1 {
		t.Fatalf("got %d constraints, want 1", len(got))
	}
	if got[0].LabelSelector == nil {
		t.Fatal("LabelSelector = nil, want the instance selector filled in")
	}
	if got[0].LabelSelector.MatchLabels[LabelInstance] != "cache" {
		t.Errorf("instance selector = %q", got[0].LabelSelector.MatchLabels[LabelInstance])
	}
}

func TestTopologySpreadKeepsAnExplicitSelector(t *testing.T) {
	own := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "platform"}}
	spec := valkeyv1alpha1.PlacementSpec{
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
			{MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, LabelSelector: own},
		},
	}

	got := TopologySpread(spec, "cache", TopologyCluster, ComponentValkey)
	if got[0].LabelSelector.MatchLabels["team"] != "platform" {
		t.Error("an explicit selector must not be replaced")
	}
}

func TestTopologySpreadEmpty(t *testing.T) {
	if got := TopologySpread(valkeyv1alpha1.PlacementSpec{}, "cache", TopologyCluster, ComponentValkey); got != nil {
		t.Errorf("TopologySpread() = %+v, want nil", got)
	}
}
