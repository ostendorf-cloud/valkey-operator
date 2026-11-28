// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strconv"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

const (
	oldRevision = "cache-abc123"
	newRevision = "cache-def456"
)

func statefulSetAt(revision string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data"},
		Status:     appsv1.StatefulSetStatus{UpdateRevision: revision},
	}
}

func podAt(name, revision string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "data",
			Labels:    map[string]string{revisionLabel: revision},
		},
	}
}

// healthy is three members with a primary, all reporting in sync.
func healthyObservation(primary string) observation {
	members := []valkeyv1alpha1.MemberStatus{
		{Name: "cache-0", Ready: true, Version: "9.1.0"},
		{Name: "cache-1", Ready: true, Version: "9.1.0"},
		{Name: "cache-2", Ready: true, Version: "9.1.0"},
	}
	for i := range members {
		if members[i].Name == primary {
			members[i].Role = string(valkey.RolePrimary)
			continue
		}
		members[i].Role = string(valkey.RoleReplica)
	}
	return observation{Members: members, Primary: primary, Primaries: []string{primary}}
}

func TestPlanUpgradeNothingToDo(t *testing.T) {
	pods := []corev1.Pod{
		podAt("cache-0", newRevision),
		podAt("cache-1", newRevision),
		podAt("cache-2", newRevision),
	}

	step := planUpgrade(statefulSetAt(newRevision), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeRollingFailover)

	if !step.Done() {
		t.Errorf("Done() = false, want true: %+v", step)
	}
	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want nothing to do", step)
	}
}

func TestPlanUpgradeRestartsAReplicaFirst(t *testing.T) {
	// Restarting the primary while replicas still run the old revision hands the role to an old
	// member and then restarts that one too, so the role would move twice.
	pods := []corev1.Pod{
		podAt("cache-0", oldRevision),
		podAt("cache-1", oldRevision),
		podAt("cache-2", oldRevision),
	}

	step := planUpgrade(statefulSetAt(newRevision), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeRollingFailover)

	if step.Failover {
		t.Error("Failover = true while replicas are still outdated")
	}
	if step.RestartPod != "cache-1" {
		t.Errorf("RestartPod = %q, want the lowest outdated replica", step.RestartPod)
	}
	if step.Outstanding != 3 {
		t.Errorf("Outstanding = %d, want 3", step.Outstanding)
	}
}

func TestPlanUpgradeRestartsOnePodPerPass(t *testing.T) {
	// Deleting two members at once can take a quorum with it.
	pods := []corev1.Pod{
		podAt("cache-0", newRevision),
		podAt("cache-1", oldRevision),
		podAt("cache-2", oldRevision),
	}

	step := planUpgrade(statefulSetAt(newRevision), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeRollingFailover)

	if step.RestartPod != "cache-1" {
		t.Errorf("RestartPod = %q, want cache-1", step.RestartPod)
	}
	if step.Outstanding != 2 {
		t.Errorf("Outstanding = %d, want 2", step.Outstanding)
	}
}

func TestPlanUpgradeFailsOverBeforeRestartingThePrimary(t *testing.T) {
	// Every replica is current, only the primary is left. It hands over first so the restart
	// hits a replica rather than the member taking writes.
	pods := []corev1.Pod{
		podAt("cache-0", oldRevision),
		podAt("cache-1", newRevision),
		podAt("cache-2", newRevision),
	}

	step := planUpgrade(statefulSetAt(newRevision), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeRollingFailover)

	if !step.Failover {
		t.Errorf("Failover = false, want a handover before the primary restarts: %+v", step)
	}
	if step.RestartPod != "" {
		t.Errorf("RestartPod = %q, want nothing restarted in the same pass", step.RestartPod)
	}
	if step.Primary != "cache-0" {
		t.Errorf("Primary = %q, want cache-0", step.Primary)
	}
}

func TestPlanUpgradeRestartsALoneMemberDirectly(t *testing.T) {
	// A single member has nobody to hand over to, and the downtime is inherent to running one
	// copy rather than something the operator can avoid.
	pods := []corev1.Pod{podAt("cache-0", oldRevision)}
	observed := observation{
		Members:   []valkeyv1alpha1.MemberStatus{{Name: "cache-0", Ready: true, Role: "primary"}},
		Primary:   "cache-0",
		Primaries: []string{"cache-0"},
	}

	step := planUpgrade(statefulSetAt(newRevision), pods, observed, valkeyv1alpha1.UpgradeRollingFailover)

	if step.Failover {
		t.Error("Failover = true with nobody to hand over to")
	}
	if step.RestartPod != "cache-0" {
		t.Errorf("RestartPod = %q, want cache-0", step.RestartPod)
	}
}

func TestPlanUpgradeWaitsWhileAMemberIsOutOfSync(t *testing.T) {
	// Taking a member away while another has no current copy leaves the instance without one.
	pods := []corev1.Pod{
		podAt("cache-0", newRevision),
		podAt("cache-1", oldRevision),
		podAt("cache-2", oldRevision),
	}

	observed := healthyObservation("cache-0")
	observed.Members[2].Ready = false

	step := planUpgrade(statefulSetAt(newRevision), pods, observed, valkeyv1alpha1.UpgradeRollingFailover)

	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want nothing while cache-2 is out of sync", step)
	}
	if step.Blocked == "" {
		t.Error("Blocked is empty, want a reason")
	}
}

func TestPlanUpgradeWaitsWhileAMemberIsUnreachable(t *testing.T) {
	pods := []corev1.Pod{
		podAt("cache-0", oldRevision),
		podAt("cache-1", oldRevision),
	}

	observed := healthyObservation("cache-0")
	observed.Members = observed.Members[:2]
	observed.Unreachable = []string{"cache-2"}

	step := planUpgrade(statefulSetAt(newRevision), pods, observed, valkeyv1alpha1.UpgradeRollingFailover)

	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want nothing while a member is missing", step)
	}
	if step.Blocked == "" {
		t.Error("Blocked is empty, want a reason")
	}
}

func TestPlanUpgradeWaitsOnASplitPrimary(t *testing.T) {
	pods := []corev1.Pod{podAt("cache-0", oldRevision), podAt("cache-1", oldRevision)}

	observed := healthyObservation("cache-0")
	observed.Primaries = []string{"cache-0", "cache-1"}
	observed.Primary = ""

	step := planUpgrade(statefulSetAt(newRevision), pods, observed, valkeyv1alpha1.UpgradeRollingFailover)

	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want nothing while the members disagree", step)
	}
}

func TestPlanUpgradeRespectsOnDelete(t *testing.T) {
	// A user who asked for OnDelete wants to restart the pods themselves.
	pods := []corev1.Pod{podAt("cache-0", oldRevision), podAt("cache-1", oldRevision)}

	step := planUpgrade(statefulSetAt(newRevision), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeOnDelete)

	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want the operator to keep its hands off", step)
	}
	if step.Outstanding != 2 {
		t.Errorf("Outstanding = %d, want it still reported", step.Outstanding)
	}
}

func TestPlanUpgradeWaitsForTheRevision(t *testing.T) {
	pods := []corev1.Pod{podAt("cache-0", oldRevision)}

	step := planUpgrade(statefulSetAt(""), pods, healthyObservation("cache-0"),
		valkeyv1alpha1.UpgradeRollingFailover)

	if step.RestartPod != "" || step.Failover {
		t.Errorf("step = %+v, want nothing without a revision to compare against", step)
	}
	if step.Blocked == "" {
		t.Error("Blocked is empty, want a reason")
	}
}

func TestRefuseDowngrade(t *testing.T) {
	tests := []struct {
		name    string
		want    string
		running []string
		wantErr bool
	}{
		{
			name:    "same version",
			want:    "9.1",
			running: []string{"9.1.0"},
		},
		{
			name:    "upgrade",
			want:    "9.2",
			running: []string{"9.1.0"},
		},
		{
			// Valkey does not support starting an older binary on a newer data directory, and
			// the operator has no way back out once it has.
			name:    "downgrade is refused",
			want:    "9.1",
			running: []string{"9.2.0"},
			wantErr: true,
		},
		{
			name:    "one member ahead is enough to refuse",
			want:    "9.1",
			running: []string{"9.1.0", "9.2.0", "9.1.0"},
			wantErr: true,
		},
		{
			name:    "a member that reports nothing is skipped",
			want:    "9.2",
			running: []string{"", "9.1.0"},
		},
		{
			name:    "an unparsable version does not block an upgrade",
			want:    "9.2",
			running: []string{"not-a-version"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var observed observation
			for i, version := range tt.running {
				observed.Members = append(observed.Members, valkeyv1alpha1.MemberStatus{
					Name:    podNameAt(i),
					Version: version,
				})
			}

			err := refuseDowngrade(tt.want, observed)
			if tt.wantErr != (err != nil) {
				t.Fatalf("refuseDowngrade() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func podNameAt(ordinal int) string {
	return "cache-" + strconv.Itoa(ordinal)
}

func TestAdvanceUpgradeHandsTheFailoverToTheTopology(t *testing.T) {
	// Who performs the handover is not the rollout's decision. A sentinel instance has to let
	// its sentinels do it, so this step only knows that it has to happen and to whom.
	var asked string
	step := upgradeStep{Failover: true, Primary: "cache-0", RestartPod: "cache-0"}

	err := advanceUpgrade(context.Background(), nil, "data", func(_ context.Context, primary string) error {
		asked = primary
		return nil
	}, step)
	if err != nil {
		t.Fatalf("advanceUpgrade() unexpected error: %v", err)
	}
	if asked != "cache-0" {
		t.Errorf("handed over from %q, want cache-0", asked)
	}
}
