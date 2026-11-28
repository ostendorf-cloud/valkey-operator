// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// Affinity turns a placement spec into a pod affinity. Members of the same instance and component
// are kept apart; nothing is said about other workloads, which is the cluster operator's business
// and not this operator's.
func Affinity(spec valkeyv1alpha1.PlacementSpec, instance string, topology Topology, component Component) *corev1.Affinity {
	mode := spec.AntiAffinity
	if mode == "" {
		mode = valkeyv1alpha1.AntiAffinityPreferred
	}
	if mode == valkeyv1alpha1.AntiAffinityNone {
		return nil
	}

	topologyKey := spec.TopologyKey
	if topologyKey == "" {
		topologyKey = corev1.LabelHostname
	}

	term := corev1.PodAffinityTerm{
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: SelectorLabels(instance, topology, component),
		},
		TopologyKey: topologyKey,
	}

	anti := &corev1.PodAntiAffinity{}
	switch mode {
	case valkeyv1alpha1.AntiAffinityRequired:
		// A cluster with fewer domains than members leaves pods pending. That is the honest
		// outcome of asking for a guarantee the cluster cannot give.
		anti.RequiredDuringSchedulingIgnoredDuringExecution = []corev1.PodAffinityTerm{term}
	case valkeyv1alpha1.AntiAffinityPreferred:
		anti.PreferredDuringSchedulingIgnoredDuringExecution = []corev1.WeightedPodAffinityTerm{{
			Weight:          100,
			PodAffinityTerm: term,
		}}
	case valkeyv1alpha1.AntiAffinityNone:
		return nil
	}

	return &corev1.Affinity{PodAntiAffinity: anti}
}

// DisruptionBudget returns the budget protecting a set of pods, or nil when a budget would do more
// harm than good.
//
// A budget is deliberately absent below two replicas: minAvailable 1 on a single pod blocks every
// drain forever, so a node could never be maintained. One unavailable member at a time is the
// right allowance for a replicated set, because that is what a rolling restart needs and what a
// failover survives.
func DisruptionBudget(replicas int32, instance string, topology Topology, component Component, labels map[string]string) *policyv1.PodDisruptionBudget {
	if replicas < 2 {
		return nil
	}

	maxUnavailable := intstr.FromInt32(1)
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:   DisruptionBudgetName(instance),
			Labels: labels,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: &maxUnavailable,
			Selector: &metav1.LabelSelector{
				MatchLabels: SelectorLabels(instance, topology, component),
			},
		},
	}
}

// SentinelDisruptionBudget protects the quorum rather than the pod count. Draining sentinels down
// to fewer than the quorum means no failover can happen, so the budget keeps that many available
// instead of allowing a fixed number of evictions.
func SentinelDisruptionBudget(replicas, quorum int32, instance string, labels map[string]string) *policyv1.PodDisruptionBudget {
	if replicas < 2 {
		return nil
	}

	minAvailable := intstr.FromInt32(quorum)
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:   SentinelName(instance),
			Labels: labels,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector: &metav1.LabelSelector{
				MatchLabels: SelectorLabels(instance, TopologySentinel, ComponentSentinel),
			},
		},
	}
}

// TopologySpread returns the user supplied constraints with the instance selector filled in, so a
// constraint does not have to repeat the label set the operator owns.
func TopologySpread(spec valkeyv1alpha1.PlacementSpec, instance string, topology Topology, component Component) []corev1.TopologySpreadConstraint {
	if len(spec.TopologySpreadConstraints) == 0 {
		return nil
	}

	out := make([]corev1.TopologySpreadConstraint, 0, len(spec.TopologySpreadConstraints))
	for _, constraint := range spec.TopologySpreadConstraints {
		if constraint.LabelSelector == nil {
			constraint.LabelSelector = &metav1.LabelSelector{
				MatchLabels: SelectorLabels(instance, topology, component),
			}
		}
		out = append(out, constraint)
	}
	return out
}
