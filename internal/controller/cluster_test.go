// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

const (
	clusterTestName      = "vk"
	clusterTestNamespace = "ns"
)

// clusterShape is the state a fake cluster starts in.
type clusterShape struct {
	shards   int32
	perShard int32
	// slotShards is the layout the slots are spread in, over the first shards. Zero assigns none.
	slotShards int32
	// met makes every member know every other one.
	met bool
	// attached makes every member above ordinal zero a replica of ordinal zero.
	attached bool
}

func shardPod(shard, ordinal int32) string {
	return valkey.PodName(valkey.ShardName(clusterTestName, shard), ordinal)
}

func nodeID(shard, ordinal int32) string { return fmt.Sprintf("node-%d-%d", shard, ordinal) }

func nodeIP(shard, ordinal int32) string { return fmt.Sprintf("10.0.%d.%d", shard, ordinal) }

// buildCluster registers one fake member per pod of the shape and returns them by pod name.
func buildCluster(t *testing.T, f *fakeCluster, shape clusterShape) map[string]*fakeMember {
	t.Helper()

	var ranges []valkey.SlotRange
	if shape.slotShards > 0 {
		var err error
		if ranges, err = valkey.SlotRanges(shape.slotShards); err != nil {
			t.Fatalf("SlotRanges(%d): %v", shape.slotShards, err)
		}
	}

	var nodes []valkey.Node
	for shard := range shape.shards {
		for ordinal := range shape.perShard {
			node := valkey.Node{
				ID:     nodeID(shard, ordinal),
				Host:   nodeIP(shard, ordinal),
				Port:   valkey.PortClient,
				Role:   valkey.RolePrimary,
				LinkUp: true,
			}
			if ordinal == 0 && int(shard) < len(ranges) {
				node.Slots = []valkey.SlotRange{ranges[shard]}
			}
			if ordinal > 0 && shape.attached {
				node.Role = valkey.RoleReplica
				node.PrimaryID = nodeID(shard, 0)
			}
			nodes = append(nodes, node)
		}
	}

	members := map[string]*fakeMember{}
	for i, self := range nodes {
		table := []valkey.Node{self}
		if shape.met {
			table = slices.Clone(nodes)
		}
		for j := range table {
			table[j].Myself = table[j].ID == self.ID
		}

		role := valkey.RolePrimary
		if self.Role == valkey.RoleReplica {
			role = valkey.RoleReplica
		}
		// SlotRanges always spreads the whole keyspace, so a shape with slots covers it all.
		var assigned int32
		if len(ranges) > 0 {
			assigned = valkey.TotalSlots
		}
		member := &fakeMember{
			NodeID: self.ID,
			Nodes:  table,
			ClusterState: valkey.ClusterState{
				OK:            shape.met && shape.slotShards > 0,
				SlotsAssigned: assigned,
			},
			Replication: valkey.Replication{Role: role, LinkUp: true, Version: "9.1.0"},
			KeysBySlot:  map[int][]string{},
		}
		shard, ordinal := int32(i)/shape.perShard, int32(i)%shape.perShard
		pod := shardPod(shard, ordinal)
		f.set(pod, member)
		members[pod] = member
	}
	return members
}

func clusterTestInstance(spec valkeyv1alpha1.ValkeyClusterSpec) (*valkeyv1alpha1.ValkeyCluster, instance) {
	owner := &valkeyv1alpha1.ValkeyCluster{
		ObjectMeta: metav1.ObjectMeta{Name: clusterTestName, Namespace: clusterTestNamespace, Generation: 1},
		Spec:       spec,
	}
	in := newInstance(owner, valkey.TopologyCluster, spec.ValkeyCommonSpec, spec.Shards*(spec.ReplicasPerShard+1))
	return owner, in
}

// podsWithIPs are the member pods as the API server would report them once scheduled.
func podsWithIPs(shape clusterShape, skip ...string) []client.Object {
	var out []client.Object
	for shard := range shape.shards {
		for ordinal := range shape.perShard {
			name := shardPod(shard, ordinal)
			if slices.Contains(skip, name) {
				continue
			}
			out = append(out, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: clusterTestNamespace},
				Status:     corev1.PodStatus{PodIP: nodeIP(shard, ordinal)},
			})
		}
	}
	return out
}

func TestReadCluster(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	shape := clusterShape{shards: 2, perShard: 2, slotShards: 2, met: true, attached: true}
	members := buildCluster(t, f, shape)
	members[shardPod(1, 1)].DialError = errors.New("connection refused")
	_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 1})

	view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, 2)

	if len(view.Members) != 3 {
		t.Fatalf("members = %d, want 3", len(view.Members))
	}
	if !slices.Equal(view.Unreachable, []string{shardPod(1, 1)}) {
		t.Errorf("unreachable = %v, want %s", view.Unreachable, shardPod(1, 1))
	}
	if got := view.observation(1).Unreachable; !slices.Equal(got, []string{shardPod(1, 1)}) {
		t.Errorf("shard 1 unreachable = %v, want %s", got, shardPod(1, 1))
	}
	if got := view.observation(0).Unreachable; len(got) != 0 {
		t.Errorf("shard 0 unreachable = %v, want none", got)
	}
	if got := covered(view.owners()); got != valkey.TotalSlots {
		t.Errorf("covered = %d, want %d", got, valkey.TotalSlots)
	}
}

func TestMeetMembers(t *testing.T) {
	t.Parallel()

	fresh := clusterShape{shards: 2, perShard: 1}
	tests := []struct {
		name        string
		shape       clusterShape
		missingPod  string
		handshake   bool
		wantMet     []string
		wantPending bool
	}{
		{
			name:        "new members",
			shape:       fresh,
			wantMet:     []string{shardPod(0, 0) + "->" + nodeIP(1, 0)},
			wantPending: true,
		},
		{
			name:        "pod without an address yet",
			shape:       fresh,
			missingPod:  shardPod(1, 0),
			wantPending: true,
		},
		{
			name:        "introduction already running",
			shape:       fresh,
			handshake:   true,
			wantPending: true,
		},
		{
			name:  "formed cluster",
			shape: clusterShape{shards: 2, perShard: 1, slotShards: 2, met: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, tt.shape)
			if tt.handshake {
				seed := members[shardPod(0, 0)]
				seed.Nodes = append(seed.Nodes, valkey.Node{ID: "random", Host: nodeIP(1, 0), Handshake: true})
			}
			c := fake.NewClientBuilder().WithScheme(authScheme(t)).
				WithObjects(podsWithIPs(tt.shape, tt.missingPod)...).Build()
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, 1)

			pending, err := meetMembers(context.Background(), c, f.dialer(), in, credentials{}, view)
			if err != nil {
				t.Fatalf("meetMembers() unexpected error: %v", err)
			}
			if pending != tt.wantPending {
				t.Errorf("pending = %v, want %v", pending, tt.wantPending)
			}
			// The pod IP, never a DNS name: CLUSTER MEET takes an address.
			if !slices.Equal(f.Met, tt.wantMet) {
				t.Errorf("met = %v, want %v", f.Met, tt.wantMet)
			}
		})
	}
}

func TestClaimSlots(t *testing.T) {
	t.Parallel()

	ranges, err := valkey.SlotRanges(3)
	if err != nil {
		t.Fatalf("SlotRanges(3): %v", err)
	}
	slotsOf := func(shard int32) string {
		return fmt.Sprintf("%s:%d-%d", shardPod(shard, 0), ranges[shard].From, ranges[shard].To)
	}

	tests := []struct {
		name      string
		shape     clusterShape
		claimShrd int32
		want      []string
	}{
		{
			name:  "new cluster",
			shape: clusterShape{shards: 3, perShard: 2, met: true},
			want:  []string{slotsOf(0), slotsOf(1), slotsOf(2)},
		},
		{
			name:      "bootstrap interrupted after the first shard",
			shape:     clusterShape{shards: 3, perShard: 2, met: true},
			claimShrd: 1,
			want:      []string{slotsOf(1), slotsOf(2)},
		},
		{
			name:  "formed cluster",
			shape: clusterShape{shards: 3, perShard: 2, slotShards: 3, met: true, attached: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, tt.shape)
			if tt.claimShrd > 0 {
				// Shard 0 claimed its range, and every member has heard of it.
				for _, member := range members {
					for i := range member.Nodes {
						if member.Nodes[i].ID == nodeID(0, 0) {
							member.Nodes[i].Slots = []valkey.SlotRange{ranges[0]}
						}
					}
				}
			}
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 3, 2)

			claimed, err := claimSlots(context.Background(), f.dialer(), in, credentials{}, view, 3)
			if err != nil {
				t.Fatalf("claimSlots() unexpected error: %v", err)
			}
			if claimed != (len(tt.want) > 0) {
				t.Errorf("claimed = %v, want %v", claimed, len(tt.want) > 0)
			}
			if !slices.Equal(f.SlotsAdded, tt.want) {
				t.Errorf("slots added = %v, want %v", f.SlotsAdded, tt.want)
			}
		})
	}
}

func TestAttachReplicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		shape       clusterShape
		unaware     bool
		want        []string
		wantPending bool
	}{
		{
			name:        "replicas not attached yet",
			shape:       clusterShape{shards: 2, perShard: 2, slotShards: 2, met: true},
			want:        []string{shardPod(0, 1) + "->" + nodeID(0, 0), shardPod(1, 1) + "->" + nodeID(1, 0)},
			wantPending: true,
		},
		{
			name:        "replica has not heard of its primary yet",
			shape:       clusterShape{shards: 2, perShard: 2, slotShards: 2, met: true},
			unaware:     true,
			want:        []string{shardPod(1, 1) + "->" + nodeID(1, 0)},
			wantPending: true,
		},
		{
			name:  "replicas attached",
			shape: clusterShape{shards: 2, perShard: 2, slotShards: 2, met: true, attached: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, tt.shape)
			if tt.unaware {
				member := members[shardPod(0, 1)]
				member.Nodes = slices.DeleteFunc(member.Nodes, func(n valkey.Node) bool { return n.ID == nodeID(0, 0) })
			}
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, 2)

			pending, err := attachReplicas(context.Background(), f.dialer(), in, credentials{}, view, 2)
			if err != nil {
				t.Fatalf("attachReplicas() unexpected error: %v", err)
			}
			if pending != tt.wantPending {
				t.Errorf("pending = %v, want %v", pending, tt.wantPending)
			}
			if !slices.Equal(f.Replicated, tt.want) {
				t.Errorf("replicated = %v, want %v", f.Replicated, tt.want)
			}
		})
	}
}

func TestReshardApproved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		policy     valkeyv1alpha1.ReshardPolicy
		annotation string
		want       bool
	}{
		{name: "automatic", policy: valkeyv1alpha1.ReshardAutomatic, want: true},
		{name: "manual without annotation", policy: valkeyv1alpha1.ReshardManual},
		{name: "manual approving another count", policy: valkeyv1alpha1.ReshardManual, annotation: "5"},
		{name: "manual approving this count", policy: valkeyv1alpha1.ReshardManual, annotation: "4", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			owner, _ := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 4, ReshardPolicy: tt.policy})
			if tt.annotation != "" {
				owner.Annotations = map[string]string{valkeyv1alpha1.ReshardAnnotation: tt.annotation}
			}
			if got := reshardApproved(owner); got != tt.want {
				t.Errorf("reshardApproved() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReshard(t *testing.T) {
	t.Parallel()

	plan, err := valkey.PlanReshard(3, 4)
	if err != nil {
		t.Fatalf("PlanReshard(3, 4): %v", err)
	}
	first := plan[0]
	slot := first.Slots.From
	source, target := shardPod(first.FromShard, 0), shardPod(first.ToShard, 0)

	tests := []struct {
		name        string
		approved    bool
		shape       clusterShape
		wantPending bool
		wantMoved   int
	}{
		{
			name:        "waiting for approval",
			shape:       clusterShape{shards: 4, perShard: 2, slotShards: 3, met: true, attached: true},
			wantPending: true,
		},
		{
			name:      "approved",
			approved:  true,
			shape:     clusterShape{shards: 4, perShard: 2, slotShards: 3, met: true, attached: true},
			wantMoved: slotsPerPass,
		},
		{
			name:     "layout already desired",
			approved: true,
			shape:    clusterShape{shards: 4, perShard: 2, slotShards: 4, met: true, attached: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, tt.shape)
			members[source].KeysBySlot[slot] = []string{"a", "b", "c"}
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 4, ReplicasPerShard: 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 4, 2)

			outcome, err := reshard(context.Background(), f.dialer(), in, credentials{}, view, 4, tt.approved)
			if err != nil {
				t.Fatalf("reshard() unexpected error: %v", err)
			}
			if outcome.Pending != tt.wantPending {
				t.Errorf("pending = %v, want %v", outcome.Pending, tt.wantPending)
			}
			if outcome.Moved != tt.wantMoved {
				t.Errorf("moved = %d, want %d", outcome.Moved, tt.wantMoved)
			}
			if tt.wantMoved == 0 {
				if len(f.SlotOps) != 0 || len(f.Migrated) != 0 {
					t.Errorf("slot ops = %v, migrated = %v, want none", f.SlotOps, f.Migrated)
				}
				return
			}

			// The order the cluster specification gives for one slot.
			targetID, sourceID := nodeID(first.ToShard, 0), nodeID(first.FromShard, 0)
			want := []string{
				fmt.Sprintf("%s:importing:%d:%s", target, slot, sourceID),
				fmt.Sprintf("%s:migrating:%d:%s", source, slot, targetID),
				fmt.Sprintf("%s:node:%d:%s", target, slot, targetID),
				fmt.Sprintf("%s:node:%d:%s", source, slot, targetID),
			}
			if !slices.Equal(f.SlotOps[:4], want) {
				t.Errorf("first slot ops = %v, want %v", f.SlotOps[:4], want)
			}
			if !slices.Contains(f.Migrated, source+"->"+target+":3") {
				t.Errorf("migrated = %v, want the keys of slot %d moved to %s", f.Migrated, slot, target)
			}
		})
	}
}

func TestMigrateSlotRollsBackBeforeKeysMove(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	members := buildCluster(t, f, clusterShape{shards: 2, perShard: 1, slotShards: 1, met: true})
	members[shardPod(0, 0)].MigratingError = errors.New("ERR busy")
	_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2})
	view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, 1)
	source, _ := view.leader(0)
	target, _ := view.leader(1)

	if err := migrateSlot(context.Background(), f.dialer(), in, credentials{}, 0, source, target); err == nil {
		t.Fatal("migrateSlot() = nil, want the migrating error")
	}

	want := []string{
		shardPod(1, 0) + ":importing:0:" + nodeID(0, 0),
		shardPod(1, 0) + ":stable:0",
		shardPod(0, 0) + ":stable:0",
	}
	if !slices.Equal(f.SlotOps, want) {
		t.Errorf("slot ops = %v, want %v", f.SlotOps, want)
	}
}

func TestRemovableShards(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		slotShards    int32
		unreachable   bool
		allowDataLoss bool
		want          []int32
		wantErr       error
	}{
		{name: "shard still holds slots", slotShards: 4},
		{name: "shard drained", slotShards: 3, want: []int32{3}},
		{name: "drained shard gone dark", slotShards: 3, unreachable: true, want: []int32{3}},
		{name: "undrained shard gone dark", slotShards: 4, unreachable: true, wantErr: errScaleInBlocked},
		{name: "undrained shard gone dark with data loss allowed", slotShards: 4, unreachable: true, allowDataLoss: true, want: []int32{3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, clusterShape{shards: 4, perShard: 2, slotShards: tt.slotShards, met: true, attached: true})
			if tt.unreachable {
				members[shardPod(3, 0)].DialError = errors.New("connection refused")
				members[shardPod(3, 1)].DialError = errors.New("connection refused")
			}
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 4, 2)

			got, err := removableShards(view, 3, 4, tt.allowDataLoss)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("removableShards() error = %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("removableShards() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestForgetDeparted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		unreachable bool
		want        int
	}{
		{name: "departed node", want: 4},
		{name: "member does not answer", unreachable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			members := buildCluster(t, f, clusterShape{shards: 2, perShard: 2, slotShards: 2, met: true, attached: true})
			for _, member := range members {
				member.Nodes = append(member.Nodes, valkey.Node{ID: "gone", Host: "10.9.9.9", Role: valkey.RolePrimary, Failing: true})
			}
			if tt.unreachable {
				members[shardPod(1, 1)].DialError = errors.New("connection refused")
			}
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, 2)

			if err := forgetDeparted(context.Background(), f.dialer(), in, credentials{}, view); err != nil {
				t.Fatalf("forgetDeparted() unexpected error: %v", err)
			}
			if len(f.Forgotten) != tt.want {
				t.Errorf("forgotten = %v, want %d entries", f.Forgotten, tt.want)
			}
			for _, entry := range f.Forgotten {
				if entry[len(entry)-len("->gone"):] != "->gone" {
					t.Errorf("forgot %s, want only the departed node", entry)
				}
			}
		})
	}
}

func TestShardStatuses(t *testing.T) {
	t.Parallel()

	f := newFakeCluster()
	buildCluster(t, f, clusterShape{shards: 3, perShard: 2, slotShards: 3, met: true, attached: true})
	_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 1})
	view := readCluster(context.Background(), f.dialer(), in, credentials{}, 3, 2)

	ranges, err := valkey.SlotRanges(3)
	if err != nil {
		t.Fatalf("SlotRanges(3): %v", err)
	}
	got := shardStatuses(view, 3)
	if len(got) != 3 {
		t.Fatalf("shards = %d, want 3", len(got))
	}
	for index, shard := range got {
		want := valkeyv1alpha1.ShardStatus{
			Index:         int32(index),
			Primary:       shardPod(int32(index), 0),
			Slots:         []string{fmt.Sprintf("%d-%d", ranges[index].From, ranges[index].To)},
			ReadyReplicas: 1,
		}
		if shard.Index != want.Index || shard.Primary != want.Primary ||
			!slices.Equal(shard.Slots, want.Slots) || shard.ReadyReplicas != want.ReadyReplicas {
			t.Errorf("shard %d = %+v, want %+v", index, shard, want)
		}
	}
}

func TestShardSchedules(t *testing.T) {
	t.Parallel()

	_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 3, ReplicasPerShard: 2})
	schedules := shardSchedules(in, 3, 2)

	names := backupScheduleNames(in, schedules)
	for index := range int32(3) {
		if want := valkey.ShardBackupScheduleName(clusterTestName, index); names[index] != want {
			t.Errorf("schedule %d = %s, want %s", index, names[index], want)
		}
		// The highest ordinal, a replica, so the dump does not land on the primary.
		want := valkey.PodFQDN(shardPod(index, 2), valkey.HeadlessServiceName(clusterTestName), clusterTestNamespace)
		if schedules[index].SourceHost != want {
			t.Errorf("schedule %d source = %s, want %s", index, schedules[index].SourceHost, want)
		}
	}
}

func TestClusterFailover(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		perShard int32
		want     []string
		wantErr  error
	}{
		{name: "replica in sync", perShard: 2, want: []string{shardPod(0, 1)}},
		{name: "no replica", perShard: 1, wantErr: errUnreachable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			buildCluster(t, f, clusterShape{shards: 2, perShard: tt.perShard, slotShards: 2, met: true, attached: true})
			_, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{Shards: 2, ReplicasPerShard: tt.perShard - 1})
			view := readCluster(context.Background(), f.dialer(), in, credentials{}, 2, tt.perShard)

			err := clusterFailover(f.dialer(), in, credentials{}, view)(context.Background(), shardPod(0, 0))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("failover error = %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(f.ClusterFailedOver, tt.want) {
				t.Errorf("failed over = %v, want %v", f.ClusterFailedOver, tt.want)
			}
		})
	}
}

func TestConvergeReshardStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		policy      valkeyv1alpha1.ReshardPolicy
		wantReason  string
		wantPending *int32
		wantMoving  bool
	}{
		{name: "manual waits", policy: valkeyv1alpha1.ReshardManual, wantReason: ReasonReshardPending, wantPending: ptr.To(int32(4))},
		{name: "automatic moves", policy: valkeyv1alpha1.ReshardAutomatic, wantReason: ReasonProgressing, wantMoving: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeCluster()
			shape := clusterShape{shards: 4, perShard: 2, slotShards: 3, met: true, attached: true}
			buildCluster(t, f, shape)
			owner, in := clusterTestInstance(valkeyv1alpha1.ValkeyClusterSpec{
				Shards: 4, ReplicasPerShard: 1, ReshardPolicy: tt.policy,
			})
			c := fake.NewClientBuilder().WithScheme(authScheme(t)).WithObjects(podsWithIPs(shape)...).Build()
			r := &ValkeyClusterReconciler{Client: c, Scheme: authScheme(t), Dialer: f.dialer()}

			status := &valkeyv1alpha1.ValkeyClusterStatus{}
			if _, err := r.converge(context.Background(), owner, status, in, credentials{}, 4); err != nil {
				t.Fatalf("converge() unexpected error: %v", err)
			}

			ready := meta.FindStatusCondition(status.Conditions, "Ready")
			if ready == nil || ready.Reason != tt.wantReason {
				t.Fatalf("ready = %+v, want reason %s", ready, tt.wantReason)
			}
			if (status.PendingShards == nil) != (tt.wantPending == nil) ||
				(status.PendingShards != nil && *status.PendingShards != *tt.wantPending) {
				t.Errorf("pending shards = %v, want %v", status.PendingShards, tt.wantPending)
			}
			if status.ReshardInProgress != tt.wantMoving {
				t.Errorf("reshard in progress = %v, want %v", status.ReshardInProgress, tt.wantMoving)
			}
			if status.SlotsAssigned != valkey.TotalSlots {
				t.Errorf("slots assigned = %d, want %d", status.SlotsAssigned, valkey.TotalSlots)
			}
			if len(status.Shards) != 4 {
				t.Errorf("shards = %d, want 4", len(status.Shards))
			}
		})
	}
}
