// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// slotsPerPass bounds how many slots one reconcile pass migrates. A shard change moves thousands of
// slots, and a pass that held them all would hold the work queue for as long as the data takes to
// move. The pass requeues and the next one picks up where this one stopped, because the plan is
// recomputed from the live owners.
const slotsPerPass = 128

// keysPerBatch is how many keys of a slot one MIGRATE carries.
const keysPerBatch = 100

// clusterMember is one member of a cluster as it reports itself.
type clusterMember struct {
	Pod   string
	Shard int32
	// Ordinal is the pod's index in its shard StatefulSet. A scale down removes the highest first.
	Ordinal int32
	// Self is the member's own entry in its node table. It is the authority on the member's
	// cluster role and on the slots it serves.
	Self valkey.Node
	// Nodes is the member's whole node table.
	Nodes []valkey.Node
	State valkey.ClusterState
	// Replication is the INFO view, which carries the version and the replication link.
	Replication valkey.Replication
}

// knows reports whether the member has a node in its table as a full member. An entry still in
// handshake carries a random id, so it never matches.
func (m clusterMember) knows(id string) bool {
	for _, node := range m.Nodes {
		if node.ID == id && !node.Handshake {
			return true
		}
	}
	return false
}

// greeting reports whether the member is still introducing itself to an address. A second
// CLUSTER MEET in that state restarts the introduction instead of finishing it, see valkey.Node.
func (m clusterMember) greeting(host string) bool {
	for _, node := range m.Nodes {
		if node.Handshake && node.Host == host {
			return true
		}
	}
	return false
}

// primary reports whether the member is a cluster primary.
func (m clusterMember) primary() bool { return m.Self.Role == valkey.RolePrimary }

// holdsSlots reports whether the member serves at least one slot.
func (m clusterMember) holdsSlots() bool { return m.primary() && len(m.Self.Slots) > 0 }

// clusterView is what the reachable members of a cluster reported.
type clusterView struct {
	// Members is one entry per member that answered, by shard and then by ordinal.
	Members []clusterMember
	// Unreachable names the pods that did not answer.
	Unreachable []string
	// Missing is Unreachable by shard index.
	Missing map[int32][]string
}

// unreachable records a pod of a shard that did not answer.
func (v *clusterView) unreachable(shard int32, pod string) {
	v.Unreachable = append(v.Unreachable, pod)
	if v.Missing == nil {
		v.Missing = map[int32][]string{}
	}
	v.Missing[shard] = append(v.Missing[shard], pod)
}

// shard returns the members of one shard that answered, in ordinal order.
func (v clusterView) shard(index int32) []clusterMember {
	var out []clusterMember
	for _, member := range v.Members {
		if member.Shard == index {
			out = append(out, member)
		}
	}
	return out
}

// leader is the member that serves a shard's slots, or that is to serve them.
//
// The member holding slots, when one does. Otherwise the first member that is still a primary,
// which is ordinal zero in a new shard: it is where the bootstrap claims the shard's slots, where
// a reshard sends them, and what the other members of the shard replicate.
func (v clusterView) leader(index int32) (clusterMember, bool) {
	members := v.shard(index)
	for _, member := range members {
		if member.holdsSlots() {
			return member, true
		}
	}
	for _, member := range members {
		if member.primary() {
			return member, true
		}
	}
	return clusterMember{}, false
}

// shardOf maps a node id onto the shard of the member that has it.
func (v clusterView) shardOf(id string) (int32, bool) {
	for _, member := range v.Members {
		if member.Self.ID == id {
			return member.Shard, true
		}
	}
	return 0, false
}

// owners is the shard serving each slot, read from what the members claim for themselves.
// A slot whose holder did not answer is valkey.Unassigned.
func (v clusterView) owners() []int32 {
	owner := make([]int32, valkey.TotalSlots)
	for slot := range owner {
		owner[slot] = valkey.Unassigned
	}
	for _, member := range v.Members {
		if !member.holdsSlots() {
			continue
		}
		for _, slots := range member.Self.Slots {
			for slot := slots.From; slot <= slots.To; slot++ {
				owner[slot] = member.Shard
			}
		}
	}
	return owner
}

// covered counts the slots the reachable members serve.
func covered(owner []int32) int32 {
	var total int32
	for _, shard := range owner {
		if shard != valkey.Unassigned {
			total++
		}
	}
	return total
}

// claimed reports whether any member's table assigns a slot of the range to any node. That
// includes nodes that did not answer, whose slots the reachable members still remember.
func (v clusterView) claimed(slots valkey.SlotRange) bool {
	for _, member := range v.Members {
		for _, node := range member.Nodes {
			for _, held := range node.Slots {
				if held.From <= slots.To && slots.From <= held.To {
					return true
				}
			}
		}
	}
	return false
}

// migrating reports whether any member has a slot importing or migrating.
func (v clusterView) migrating() bool {
	for _, member := range v.Members {
		if member.Self.Migrating {
			return true
		}
	}
	return false
}

// state is the cluster state as the first member holding slots reports it, which is a member of
// the cluster that serves the keyspace. A member that has not been met yet reports a cluster of
// its own.
func (v clusterView) state() valkey.ClusterState {
	for _, member := range v.Members {
		if member.holdsSlots() {
			return member.State
		}
	}
	if len(v.Members) > 0 {
		return v.Members[0].State
	}
	return valkey.ClusterState{}
}

// observation is the shard in the shape rollUpgrade and labelPodRoles take.
//
// The links are resolved through the cluster's node ids rather than through the replication
// host: a cluster replica reports its primary by the address it was met on, not by a DNS name.
func (v clusterView) observation(index int32) observation {
	out := observation{
		Offsets:    map[string]int64{},
		Keys:       map[string]int64{},
		Attached:   map[string]int{},
		FollowedBy: map[string][]string{},
	}

	members := v.shard(index)
	podByID := make(map[string]string, len(members))
	for _, member := range members {
		podByID[member.Self.ID] = member.Pod
	}

	for _, member := range members {
		role := member.Replication.Role
		out.Members = append(out.Members, valkeyv1alpha1.MemberStatus{
			Name:    member.Pod,
			Role:    string(role),
			Version: member.Replication.Version,
			Ready:   member.Replication.LinkUp,
		})
		out.Offsets[member.Pod] = member.Replication.Offset
		out.Keys[member.Pod] = member.Replication.Keys
		out.Attached[member.Pod] = member.Replication.ConnectedReplicas

		switch role {
		case valkey.RolePrimary:
			out.Primaries = append(out.Primaries, member.Pod)
		case valkey.RoleReplica:
			if member.Replication.LinkUp {
				out.InSyncReplicas++
			}
			if primary, ok := podByID[member.Self.PrimaryID]; ok {
				out.FollowedBy[primary] = append(out.FollowedBy[primary], member.Pod)
			}
		case valkey.RoleUnknown:
			// Reachable, but neither a primary nor a usable replica.
		}
	}

	out.Unreachable = append(out.Unreachable, v.Missing[index]...)

	if len(out.Primaries) == 1 {
		out.Primary = out.Primaries[0]
	}
	return out
}

// dialClusterMember opens an admin connection to one member, with the instance's TLS settings.
func dialClusterMember(dial dialer, in instance, creds credentials, pod string) (admin, error) {
	conn, err := dialerOrDefault(dial)(dialOptions{
		Host:     valkey.PodFQDN(pod, valkey.HeadlessServiceName(in.Name), in.Namespace),
		Port:     memberPort(in.Spec.TLS),
		Password: creds.Password,
		TLS:      creds.TLS,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", errUnreachable, pod, err)
	}
	return conn, nil
}

// readCluster asks every member of every shard StatefulSet what it is and whom it knows.
//
// The members are the source of truth. Nothing here is read from the status: a failover moves a
// primary and gossip moves a slot without the operator being involved.
func readCluster(ctx context.Context, dial dialer, in instance, creds credentials, shards, perShard int32) clusterView {
	var view clusterView
	for shard := int32(0); shard < shards; shard++ {
		set := valkey.ShardName(in.Name, shard)
		for ordinal := int32(0); ordinal < perShard; ordinal++ {
			pod := valkey.PodName(set, ordinal)
			member, err := readClusterMember(ctx, dial, in, creds, pod)
			if err != nil {
				view.unreachable(shard, pod)
				continue
			}
			member.Pod = pod
			member.Shard = shard
			member.Ordinal = ordinal
			view.Members = append(view.Members, member)
		}
	}
	return view
}

func readClusterMember(ctx context.Context, dial dialer, in instance, creds credentials, pod string) (clusterMember, error) {
	conn, err := dialClusterMember(dial, in, creds, pod)
	if err != nil {
		return clusterMember{}, err
	}
	defer conn.Close()

	id, err := conn.ClusterMyID(ctx)
	if err != nil {
		return clusterMember{}, fmt.Errorf("cluster myid of %s: %w", pod, err)
	}
	nodes, err := conn.ClusterNodes(ctx)
	if err != nil {
		return clusterMember{}, fmt.Errorf("cluster nodes of %s: %w", pod, err)
	}
	state, err := conn.ClusterState(ctx)
	if err != nil {
		return clusterMember{}, fmt.Errorf("cluster info of %s: %w", pod, err)
	}
	replication, err := conn.Replication(ctx)
	if err != nil {
		return clusterMember{}, fmt.Errorf("replication of %s: %w", pod, err)
	}

	member := clusterMember{Nodes: nodes, State: state, Replication: replication}
	found := false
	for _, node := range nodes {
		if node.ID == id {
			member.Self = node
			found = true
			break
		}
	}
	if !found {
		return clusterMember{}, fmt.Errorf("%s does not list itself as %s", pod, id)
	}
	return member, nil
}

// meetMembers introduces every member the seed does not know yet, and reports whether any
// introduction is still outstanding.
//
// The seed is a member that already serves slots where there is one, so new members join the
// cluster that holds the data rather than the other way round.
//
// CLUSTER MEET is given the pod IP, not its DNS name. The CLUSTER MEET documentation
// (valkey.io/commands/cluster-meet) names the first argument an ip and says an invalid address
// returns an error. The port is the client port the member serves on, because the bus port
// defaults to that port plus 10000 according to the same page. With tls-cluster on,
// src/cluster_legacy.c derives the bus from defaultClientPort(), which returns the TLS port, so
// the TLS port is the right one to give. Both read on the Valkey unstable branch.
func meetMembers(ctx context.Context, c client.Client, dial dialer, in instance, creds credentials, view clusterView) (bool, error) {
	if len(view.Members) == 0 {
		return true, nil
	}

	seed := view.Members[0]
	for _, member := range view.Members {
		if member.holdsSlots() {
			seed = member
			break
		}
	}

	var conn admin
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()

	pending := false
	for _, member := range view.Members {
		if member.Pod == seed.Pod || seed.knows(member.Self.ID) {
			continue
		}
		pending = true

		ip, err := podIP(ctx, c, in.Namespace, member.Pod)
		if err != nil {
			return true, err
		}
		if ip == "" || seed.greeting(ip) {
			continue
		}

		if conn == nil {
			if conn, err = dialClusterMember(dial, in, creds, seed.Pod); err != nil {
				return true, err
			}
		}
		if err := conn.ClusterMeet(ctx, ip, memberPort(in.Spec.TLS)); err != nil {
			return true, fmt.Errorf("meet %s from %s: %w", member.Pod, seed.Pod, err)
		}
	}
	return pending, nil
}

// claimSlots assigns each shard of the desired layout the slots nobody serves yet, and reports
// whether it assigned any.
//
// This is the bootstrap of a new cluster, and the resumption of one that was interrupted between
// shards. A range any member's table assigns to any node is left alone, the nodes that did not
// answer included: that range has keys somewhere, and moving it is a reshard, not a claim.
func claimSlots(ctx context.Context, dial dialer, in instance, creds credentials, view clusterView, shards int32) (bool, error) {
	ranges, err := valkey.SlotRanges(shards)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidSpec, err)
	}

	claimed := false
	for index, slots := range ranges {
		if view.claimed(slots) {
			continue
		}
		leader, ok := view.leader(int32(index))
		if !ok {
			continue
		}

		conn, err := dialClusterMember(dial, in, creds, leader.Pod)
		if err != nil {
			return claimed, err
		}
		err = conn.ClusterAddSlots(ctx, slots)
		conn.Close()
		if err != nil {
			return claimed, fmt.Errorf("assign slots %d-%d to %s: %w", slots.From, slots.To, leader.Pod, err)
		}
		claimed = true
	}
	return claimed, nil
}

// attachReplicas makes every other member of a shard a replica of the shard's leader, and reports
// whether any member still has to be attached.
//
// A member is attached only when it serves no slot. A replica that follows another member of its
// own shard is left alone, because that is the arrangement the cluster chose in a failover. A
// replica that follows a member of another shard is moved, which drops nothing: a replica's data
// is a copy of its primary's.
//
// CLUSTER REPLICATE is refused with "Unknown node" while the member has not learned of the leader
// yet. That is gossip still spreading, so the member's own table is checked first and the member
// is waited for, rather than the refusal being read as a failure.
func attachReplicas(ctx context.Context, dial dialer, in instance, creds credentials, view clusterView, shards int32) (bool, error) {
	pending := false
	for index := int32(0); index < shards; index++ {
		leader, ok := view.leader(index)
		if !ok {
			continue
		}

		for _, member := range view.shard(index) {
			if member.Pod == leader.Pod || member.holdsSlots() {
				continue
			}
			if !member.primary() {
				if member.Self.PrimaryID == leader.Self.ID {
					continue
				}
				if follows, known := view.shardOf(member.Self.PrimaryID); known && follows == index {
					continue
				}
			}

			pending = true
			if !member.knows(leader.Self.ID) {
				continue
			}

			conn, err := dialClusterMember(dial, in, creds, member.Pod)
			if err != nil {
				return true, err
			}
			err = conn.ClusterReplicate(ctx, leader.Self.ID)
			conn.Close()
			if err != nil {
				return true, fmt.Errorf("attach %s to %s: %w", member.Pod, leader.Pod, err)
			}
		}
	}
	return pending, nil
}

// forgetDeparted drops nodes that no pod answers for from every member's table.
//
// A member whose pod is gone stays in the other members' tables, flagged as failing. Only nodes
// that are failing and serve no slot are dropped, and only while every pod answered, so an id
// that none of them reports really belongs to no current pod.
//
// CLUSTER FORGET is refused on a replica for its own primary, so such a pair is skipped. The
// documentation says a forgotten node is banned for 60 seconds, so it does not come back by
// gossip while the others are told in the same pass. Not checked against a running server.
func forgetDeparted(ctx context.Context, dial dialer, in instance, creds credentials, view clusterView) error {
	if len(view.Unreachable) > 0 {
		return nil
	}

	var departed []string
	for _, node := range departedNodes(view) {
		if len(node.Slots) == 0 {
			departed = append(departed, node.ID)
		}
	}
	return forgetNodes(ctx, dial, in, creds, view, departed)
}

// departedNodes are the nodes some member's table lists as failing that no current member is. A
// node counts as holding slots when any table says so.
func departedNodes(view clusterView) []valkey.Node {
	current := make(map[string]struct{}, len(view.Members))
	for _, member := range view.Members {
		current[member.Self.ID] = struct{}{}
	}

	var departed []valkey.Node
	for _, member := range view.Members {
		for _, node := range member.Nodes {
			if _, ok := current[node.ID]; ok || node.Handshake || !node.Failing {
				continue
			}
			at := slices.IndexFunc(departed, func(seen valkey.Node) bool { return seen.ID == node.ID })
			if at < 0 {
				departed = append(departed, node)
			} else {
				if len(departed[at].Slots) == 0 {
					departed[at].Slots = node.Slots
				}
				departed[at].Failed = departed[at].Failed || node.Failed
			}
		}
	}
	return departed
}

// forgetNodes drops the given node ids from every member's table that has them.
func forgetNodes(
	ctx context.Context, dial dialer, in instance, creds credentials, view clusterView, departed []string,
) error {
	if len(departed) == 0 {
		return nil
	}

	for _, member := range view.Members {
		var forget []string
		for _, id := range departed {
			if member.Self.PrimaryID != id && member.knows(id) {
				forget = append(forget, id)
			}
		}
		if len(forget) == 0 {
			continue
		}

		conn, err := dialClusterMember(dial, in, creds, member.Pod)
		if err != nil {
			return err
		}
		for _, id := range forget {
			if err := conn.ClusterForget(ctx, id); err != nil {
				conn.Close()
				return fmt.Errorf("forget %s on %s: %w", id, member.Pod, err)
			}
		}
		conn.Close()
	}
	return nil
}

// reclaimLostSlots gives the slots nobody serves to the desired shard leaders after a scale in
// that accepted data loss, and reports whether it assigned any.
//
// A shard removed with spec.allowDataLossOnScaleIn leaves its slots assigned to nodes that no pod
// answers for. The CLUSTER ADDSLOTS documentation says a node refuses slots that already belong to
// some other node, so those nodes are dropped from every member's table first. clusterDelNode()
// in src/cluster_legacy.c calls clusterDelSlot() for every slot the node serves, which leaves them
// unassigned, and the CLUSTER FORGET documentation adds the 60 second ban against gossip bringing
// the node back. The slots are then added on the leader of the desired shard whose range holds
// them. Each run of unserved slots is cut along the desired ranges, so the reshard that follows
// has nothing to move for them.
//
// It acts only on a scale in. A node that vanished for another reason, such as a pod evicted from
// a shard that has a replica, must not lose its slots to an empty replacement: the replica holds
// the data and takes over once its election runs. So it waits while any departed node is only
// suspected (fail?, which the CLUSTER NODES documentation describes as one node's view that a
// majority has not confirmed) or is still followed by a current member. It also needs more
// slot owning nodes in the tables than the spec has shards, which is what a removed shard leaves
// behind. Once the departed nodes are forgotten that count falls back to the shard count, so a pass
// that stopped after the forget finds no departed node and carries on with the unserved slots.
//
// A cluster that serves no slot at all is a new one, which claimSlots forms. The caller makes sure
// every member answered. Unserved slots are read from what the members claim, so a pass that
// stopped halfway resumes with the slots that are still open.
//
// The wait for fail can last for good. markNodeAsFailingIfNeeded() in src/cluster_legacy.c needs
// failure reports from a majority, needed_quorum = size/2 + 1, and clusterUpdateState() counts in
// size every primary that owns slots, whatever its flags, see clusterNodeIsVotingPrimary(). So a
// scale in that leaves fewer than a majority of the slot owning primaries reachable never gets fail
// on the removed nodes. The second result names the departed nodes still waiting for fail, sorted,
// so the caller can say what the pass waits for. Nothing is reclaimed without a confirmed fail.
func reclaimLostSlots(
	ctx context.Context, dial dialer, in instance, creds credentials, view clusterView, shards int32,
) (bool, []string, error) {
	owner := view.owners()
	if served := covered(owner); served == 0 || served == valkey.TotalSlots {
		return false, nil, nil
	}

	departed := departedNodes(view)
	var lost, waiting []string
	for _, node := range departed {
		if !node.Failed {
			waiting = append(waiting, node.ID)
		}
		lost = append(lost, node.ID)
	}
	if len(waiting) > 0 {
		slices.Sort(waiting)
		return false, waiting, nil
	}
	for _, id := range lost {
		if view.followed(id) {
			return false, nil, nil
		}
	}
	if len(departed) > 0 && view.slotOwners() <= int(shards) {
		return false, nil, nil
	}

	// A node that just left has no failure flag yet, so departedNodes does not list it and the
	// checks above never saw it. Its slots are unserved all the same. They are given out only when
	// every table that assigns them names a lost node, or no table assigns them at all, which is
	// what a pass that stopped after the forget leaves behind. Otherwise the claim would come from
	// an empty replacement while a replica still follows the old node. clusterUpdateSlotsConfigWith()
	// in src/cluster_legacy.c rebinds a slot to a claimant only when the slot has no owner, the
	// current owner's configEpoch is lower than the claimant's, or a failover was granted. ADDSLOTS
	// gives the claimant no new epoch, so members that still list the old owner keep it, and the
	// cluster is left split on who serves the slot.
	runs := unservedRuns(owner)
	if view.assignedOutside(runs, lost) {
		return false, nil, nil
	}
	if err := forgetNodes(ctx, dial, in, creds, view, lost); err != nil {
		return false, nil, err
	}

	ranges, err := valkey.SlotRanges(shards)
	if err != nil {
		return false, nil, fmt.Errorf("%w: %w", errInvalidSpec, err)
	}

	reclaimed := false
	for _, run := range runs {
		for index, desired := range ranges {
			piece := valkey.SlotRange{From: max(run.From, desired.From), To: min(run.To, desired.To)}
			if piece.From > piece.To {
				continue
			}
			leader, ok := view.leader(int32(index))
			if !ok {
				return reclaimed, nil, fmt.Errorf("%w: shard %d has no primary to take slots %d-%d",
					errUnreachable, index, piece.From, piece.To)
			}

			conn, err := dialClusterMember(dial, in, creds, leader.Pod)
			if err != nil {
				return reclaimed, nil, err
			}
			err = conn.ClusterAddSlots(ctx, piece)
			conn.Close()
			if err != nil {
				return reclaimed, nil, fmt.Errorf("reassign slots %d-%d to %s: %w", piece.From, piece.To, leader.Pod, err)
			}
			reclaimed = true
		}
	}
	return reclaimed, nil, nil
}

// slotsIncompleteError is the error of a pass that ends with slots nobody serves. When the pass
// waits for fail on departed nodes it names them, in the order given, so the message stays the same
// from one pass to the next.
func slotsIncompleteError(served int32, waiting []string) error {
	if len(waiting) == 0 {
		return fmt.Errorf("%w: %d of %d slots served", errSlotsIncomplete, served, valkey.TotalSlots)
	}
	return fmt.Errorf("%w: %d of %d slots served, waiting for fail on %s",
		errSlotsIncomplete, served, valkey.TotalSlots, strings.Join(waiting, ", "))
}

// unservedRuns are the runs of slots no member serves.
func unservedRuns(owner []int32) []valkey.SlotRange {
	var runs []valkey.SlotRange
	for slot := 0; slot < len(owner); slot++ {
		if owner[slot] != valkey.Unassigned {
			continue
		}
		if last := len(runs) - 1; last >= 0 && runs[last].To == slot-1 {
			runs[last].To = slot
			continue
		}
		runs = append(runs, valkey.SlotRange{From: slot, To: slot})
	}
	return runs
}

// handOffRemovedPrimaries fails a shard's primary over to a replica that survives a smaller
// replica count, when the primary sits on an ordinal the smaller count removes, and reports whether
// it asked for any handover.
//
// The StatefulSet controller removes the highest ordinals on a scale down whatever the update
// strategy is, so OnDelete does not protect a primary there. The count is lowered only in a pass
// that finds every primary on a surviving ordinal. CLUSTER FAILOVER without an option is the
// coordinated form, see cmdClusterFailover, so writes the primary acknowledged reach the replica
// first. The failover completes asynchronously, which is why the next pass reads the members again.
//
// A pass that comes before the earlier failover has finished sends the command again. The
// CLUSTER FAILOVER branch of clusterCommandSpecial() in src/cluster_legacy.c does not check for a
// manual failover in flight. It calls resetManualFailover() and sets mf_end to now plus the manual
// failover timeout, so the repeat restarts the handover, with the same replica, and does no harm.
func handOffRemovedPrimaries(
	ctx context.Context, dial dialer, in instance, creds credentials, view clusterView, sets, perShard int32,
) (bool, error) {
	handed := false
	for index := range sets {
		leader, ok := view.leader(index)
		if !ok {
			return handed, fmt.Errorf("%w: shard %d has no primary, replicas are not removed", errUnreachable, index)
		}
		if leader.Ordinal < perShard {
			continue
		}

		var survivor clusterMember
		found := false
		for _, member := range view.shard(index) {
			if member.Ordinal < perShard && !member.primary() &&
				member.Self.PrimaryID == leader.Self.ID && member.Replication.LinkUp {
				survivor, found = member, true
				break
			}
		}
		if !found {
			return handed, fmt.Errorf("%w: %s is the primary of shard %d and no replica that stays is in sync",
				errUnreachable, leader.Pod, index)
		}

		conn, err := dialClusterMember(dial, in, creds, survivor.Pod)
		if err != nil {
			return handed, err
		}
		err = conn.ClusterFailover(ctx)
		conn.Close()
		if err != nil {
			return handed, fmt.Errorf("hand %s over to %s: %w", leader.Pod, survivor.Pod, err)
		}
		handed = true
	}
	return handed, nil
}

// serves reports whether the member is a primary that serves the slot.
func (m clusterMember) serves(slot int) bool {
	if !m.primary() {
		return false
	}
	for _, slots := range m.Self.Slots {
		if slots.From <= slot && slot <= slots.To {
			return true
		}
	}
	return false
}

// followed reports whether a member that answered replicates the node.
func (v clusterView) followed(id string) bool {
	return slices.ContainsFunc(v.Members, func(m clusterMember) bool { return m.Self.PrimaryID == id })
}

// assignedOutside reports whether any member's table assigns a slot of the runs to a node that is
// not in lost.
func (v clusterView) assignedOutside(runs []valkey.SlotRange, lost []string) bool {
	for _, member := range v.Members {
		for _, node := range member.Nodes {
			if slices.Contains(lost, node.ID) {
				continue
			}
			for _, held := range node.Slots {
				for _, run := range runs {
					if held.From <= run.To && run.From <= held.To {
						return true
					}
				}
			}
		}
	}
	return false
}

// slotOwners counts the distinct nodes any member's table lists as serving a slot, the departed
// ones included.
func (v clusterView) slotOwners() int {
	seen := map[string]struct{}{}
	for _, member := range v.Members {
		for _, node := range member.Nodes {
			if len(node.Slots) > 0 {
				seen[node.ID] = struct{}{}
			}
		}
	}
	return len(seen)
}

// memberByID finds the member that answered with the node id.
func (v clusterView) memberByID(id string) (clusterMember, bool) {
	for _, member := range v.Members {
		if member.Self.ID == id {
			return member, true
		}
	}
	return clusterMember{}, false
}

// resumeOpenSlots finishes the moves a failed pass left open, and reports whether it did any.
//
// The CLUSTER NODES documentation puts the importing and migrating marks on the node's own line,
// as [slot->-target] on the source and [slot-<-source] on the target, so the node table does say
// where a move was going. Each open slot is taken from the line that carries it, whichever end
// that is, and the move is run again from the start: marking a slot importing or migrating again
// is harmless, the keys still on the source are the ones left to move, and the slot is assigned
// last. A peer that no member answers for cannot be resumed to, and is reported.
func resumeOpenSlots(
	ctx context.Context, dial dialer, in instance, creds credentials, view clusterView,
) (bool, error) {
	seen := map[int]struct{}{}
	resumed := false
	for _, member := range view.Members {
		for _, open := range member.Self.Open {
			if _, done := seen[open.Slot]; done {
				continue
			}
			seen[open.Slot] = struct{}{}

			sourceID, targetID := member.Self.ID, open.Peer
			if open.Importing {
				sourceID, targetID = open.Peer, member.Self.ID
			}
			source, ok := view.memberByID(sourceID)
			if !ok {
				return resumed, fmt.Errorf("%w: slot %d is open and its source %s does not answer",
					errSlotsIncomplete, open.Slot, sourceID)
			}
			target, ok := view.memberByID(targetID)
			if !ok {
				return resumed, fmt.Errorf("%w: slot %d is open and its target %s does not answer",
					errSlotsIncomplete, open.Slot, targetID)
			}
			if err := finishMove(ctx, dial, in, creds, open.Slot, source, target); err != nil {
				return resumed, err
			}
			resumed = true
		}
	}
	return resumed, nil
}

// finishMove completes one slot move that was started earlier.
//
// When the target already serves the slot, only the source still has the mark: the CLUSTER SETSLOT
// documentation orders the target first and the source second, so the interrupted step was the
// second. The source is told the owner, which clears its migrating mark. Otherwise the whole move
// runs again.
func finishMove(
	ctx context.Context, dial dialer, in instance, creds credentials, slot int, source, target clusterMember,
) error {
	if !target.serves(slot) {
		return migrateSlot(ctx, dial, in, creds, slot, source, target, true)
	}

	src, err := dialClusterMember(dial, in, creds, source.Pod)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := src.ClusterSetSlotNode(ctx, slot, target.Self.ID); err != nil {
		return fmt.Errorf("assign slot %d to %s on %s: %w", slot, target.Pod, source.Pod, err)
	}
	return nil
}

// reshardOutcome is what a reshard pass found and did.
type reshardOutcome struct {
	// Moves is how many slot runs the plan still holds.
	Moves int
	// Pending is set when the plan waits for the approval annotation.
	Pending bool
	// Moved is how many slots this pass migrated.
	Moved int
}

// reshardApproved reports whether a shard count change may move slots.
//
// Under Manual the annotation has to name the shard count being moved to, so an annotation left
// over from an earlier change does not approve a later one.
func reshardApproved(instance *valkeyv1alpha1.ValkeyCluster) bool {
	if instance.Spec.ReshardPolicy != valkeyv1alpha1.ReshardManual {
		return true
	}
	return instance.GetAnnotations()[valkeyv1alpha1.ReshardAnnotation] == strconv.Itoa(int(instance.Spec.Shards))
}

// reshard moves slots towards the desired layout, at most slotsPerPass of them per pass.
//
// The plan is computed from the slots the members serve, so a reshard interrupted halfway resumes
// with the slot it stopped at. The caller has already made sure every member answered and every
// slot is served.
func reshard(
	ctx context.Context, dial dialer, in instance, creds credentials, view clusterView,
	shards int32, approved bool,
) (reshardOutcome, error) {
	moves, err := valkey.PlanSlotMoves(view.owners(), shards)
	if err != nil {
		return reshardOutcome{}, fmt.Errorf("%w: %w", errSlotsIncomplete, err)
	}

	outcome := reshardOutcome{Moves: len(moves)}
	if len(moves) == 0 {
		return outcome, nil
	}
	if !approved {
		outcome.Pending = true
		return outcome, nil
	}

	for _, move := range moves {
		source, ok := view.leader(move.FromShard)
		if !ok {
			return outcome, fmt.Errorf("%w: shard %d has no primary to move slots from", errUnreachable, move.FromShard)
		}
		target, ok := view.leader(move.ToShard)
		if !ok {
			return outcome, fmt.Errorf("%w: shard %d has no primary to move slots to", errUnreachable, move.ToShard)
		}

		for slot := move.Slots.From; slot <= move.Slots.To; slot++ {
			if outcome.Moved >= slotsPerPass {
				return outcome, nil
			}
			if err := migrateSlot(ctx, dial, in, creds, slot, source, target, false); err != nil {
				return outcome, err
			}
			outcome.Moved++
		}
	}
	return outcome, nil
}

// migrateSlot moves one slot and its keys from one primary to another.
//
// The order is the one the cluster specification gives for live resharding: the target marks the
// slot importing, then the source marks it migrating, then the keys move, then the target and
// after it the source are told the new owner. Taken from the cluster specification and the
// CLUSTER SETSLOT documentation, not checked against a running server.
//
// A failure before any key has moved rolls both marks back with SETSLOT STABLE. A failure while
// keys move leaves the marks in place: some keys already live on the target, and a stable slot on
// the source would hide them. The node's own CLUSTER NODES line reports the open slot and the node
// on the other side, so the next pass reads that and runs the move again, see resumeOpenSlots.
//
// A resumed move never rolls back. Keys may already sit on the target, so a failure to mark the
// slot again must leave the marks as they are, for the same reason as a failure while keys move.
func migrateSlot(
	ctx context.Context, dial dialer, in instance, creds credentials, slot int,
	source, target clusterMember, resume bool,
) error {
	src, err := dialClusterMember(dial, in, creds, source.Pod)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := dialClusterMember(dial, in, creds, target.Pod)
	if err != nil {
		return err
	}
	defer dst.Close()

	rollback := func(cause error) error {
		if resume {
			return cause
		}
		// Best effort: the slot is reported either way, and the cause is the error that matters.
		_ = dst.ClusterSetSlotStable(ctx, slot)
		_ = src.ClusterSetSlotStable(ctx, slot)
		return cause
	}

	if err := dst.ClusterSetSlotImporting(ctx, slot, source.Self.ID); err != nil {
		return rollback(fmt.Errorf("mark slot %d importing on %s: %w", slot, target.Pod, err))
	}
	if err := src.ClusterSetSlotMigrating(ctx, slot, target.Self.ID); err != nil {
		return rollback(fmt.Errorf("mark slot %d migrating on %s: %w", slot, source.Pod, err))
	}

	// MIGRATE connects from the source to the target. migrateGetSocket() in src/cluster.c creates
	// the connection with connTypeOfCluster(), which is TLS under tls-cluster, so with TLS on the
	// TLS port is the one it is given.
	host := valkey.PodFQDN(target.Pod, valkey.HeadlessServiceName(in.Name), in.Namespace)
	port := memberPort(in.Spec.TLS)
	for {
		keys, err := src.KeysInSlot(ctx, slot, keysPerBatch)
		if err != nil {
			return fmt.Errorf("list keys of slot %d on %s: %w", slot, source.Pod, err)
		}
		if len(keys) == 0 {
			break
		}
		if err := src.MigrateKeys(ctx, host, port, keys); err != nil {
			return fmt.Errorf("migrate slot %d from %s to %s: %w", slot, source.Pod, target.Pod, err)
		}
	}

	if err := dst.ClusterSetSlotNode(ctx, slot, target.Self.ID); err != nil {
		return fmt.Errorf("assign slot %d to %s on %s: %w", slot, target.Pod, target.Pod, err)
	}
	if err := src.ClusterSetSlotNode(ctx, slot, target.Self.ID); err != nil {
		return fmt.Errorf("assign slot %d to %s on %s: %w", slot, target.Pod, source.Pod, err)
	}
	return nil
}

// removableShards are the shard StatefulSets at or above the desired count that may be deleted.
//
// A shard goes once none of its members serves a slot. When some of its members did not answer,
// they may serve slots nobody else does: the shard goes only if the members that did answer
// serve the whole keyspace between them. Otherwise removing it drops keys, which is refused unless
// spec.allowDataLossOnScaleIn is set.
func removableShards(view clusterView, shards, sets int32, allowDataLoss bool) ([]int32, error) {
	whole := covered(view.owners()) == valkey.TotalSlots

	var out []int32
	for index := shards; index < sets; index++ {
		draining := false
		for _, member := range view.shard(index) {
			if member.holdsSlots() {
				draining = true
				break
			}
		}
		if draining {
			// Its slots move off through the reshard first.
			continue
		}

		missing := view.Missing[index]
		if len(missing) == 0 || whole || allowDataLoss {
			out = append(out, index)
			continue
		}
		return out, fmt.Errorf("%w: shard %d cannot be drained, %v do not answer and %d slots are not served; "+
			"spec.allowDataLossOnScaleIn removes it anyway", errScaleInBlocked, index, missing,
			valkey.TotalSlots-covered(view.owners()))
	}
	return out, nil
}

// existingShardSets returns how many shard StatefulSets exist, as one past the highest index.
//
// A shard above the desired count stays until it is drained, so the StatefulSets to keep are the
// desired ones and every one still standing above them. The second result is the largest pod
// count any of them has, which a lower replicasPerShard may not cut until the primaries are off
// the ordinals it removes.
func existingShardSets(ctx context.Context, c client.Client, name, namespace string) (int32, int32, error) {
	var sets appsv1.StatefulSetList
	if err := c.List(ctx, &sets,
		client.InNamespace(namespace),
		client.MatchingLabels(valkey.SelectorLabels(name, valkey.TopologyCluster, valkey.ComponentValkey)),
	); err != nil {
		return 0, 0, fmt.Errorf("list shard statefulsets: %w", err)
	}

	prefix := name + "-shard-"
	count, width := int32(0), int32(0)
	for _, set := range sets.Items {
		suffix, ok := strings.CutPrefix(set.Name, prefix)
		if !ok {
			continue
		}
		index, err := strconv.ParseInt(suffix, 10, 32)
		if err != nil || index < 0 {
			continue
		}
		if int32(index)+1 > count {
			count = int32(index) + 1
		}
		if set.Spec.Replicas != nil {
			width = max(width, *set.Spec.Replicas)
		}
	}
	return count, width, nil
}

// applyShardSet applies the StatefulSet of one shard with the given pod count.
func applyShardSet(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object,
	in instance, configHash string, index, replicas int32,
) error {
	set := valkey.MemberStatefulSet(valkey.MemberOptions{
		Instance:   in.Name,
		Namespace:  in.Namespace,
		Topology:   in.Topology,
		Replicas:   replicas,
		Spec:       in.Spec,
		ConfigHash: configHash,
		Labels:     in.Labels,
		Name:       valkey.ShardName(in.Name, index),
		Shard:      ptr.To(index),
	})
	return apply(ctx, c, scheme, owner, set)
}

// shardStatuses is the per shard view the status publishes.
func shardStatuses(view clusterView, sets int32) []valkeyv1alpha1.ShardStatus {
	out := make([]valkeyv1alpha1.ShardStatus, 0, sets)
	for index := int32(0); index < sets; index++ {
		status := valkeyv1alpha1.ShardStatus{Index: index}
		leader, ok := view.leader(index)
		if ok {
			status.Primary = leader.Pod
			for _, slots := range leader.Self.Slots {
				status.Slots = append(status.Slots, fmt.Sprintf("%d-%d", slots.From, slots.To))
			}
			for _, member := range view.shard(index) {
				if !member.primary() && member.Self.PrimaryID == leader.Self.ID && member.Replication.LinkUp {
					status.ReadyReplicas++
				}
			}
		}
		out = append(out, status)
	}
	return out
}

// clusterFailover hands a shard's primary role to one of its replicas, for rollUpgrade.
//
// The handover is CLUSTER FAILOVER issued on a replica of the primary, which takes over the
// primary's slots once it has caught up. The CLUSTER FAILOVER documentation says the command can
// only be sent to a replica. The replica is one that follows the primary and has its link up.
func clusterFailover(dial dialer, in instance, creds credentials, view clusterView) failoverFunc {
	return func(ctx context.Context, primary string) error {
		var primaryID string
		for _, member := range view.Members {
			if member.Pod == primary {
				primaryID = member.Self.ID
			}
		}

		for _, member := range view.Members {
			if member.primary() || member.Self.PrimaryID != primaryID || !member.Replication.LinkUp {
				continue
			}
			conn, err := dialClusterMember(dial, in, creds, member.Pod)
			if err != nil {
				return err
			}
			err = conn.ClusterFailover(ctx)
			conn.Close()
			if err != nil {
				return fmt.Errorf("hand %s over to %s: %w", primary, member.Pod, err)
			}
			return nil
		}
		return fmt.Errorf("%w: %s has no replica in sync to hand over to", errUnreachable, primary)
	}
}

// shardSchedules builds one backup schedule per shard.
func shardSchedules(in instance, shards, replicasPerShard int32) []backupSchedule {
	out := make([]backupSchedule, 0, shards)
	for shard := int32(0); shard < shards; shard++ {
		set := valkey.ShardName(in.Name, shard)
		// The highest ordinal is a replica wherever the shard has one, so the dump does not
		// land on the member taking writes. A replica holds the shard's whole data set.
		ordinal := replicasPerShard
		pod := valkey.PodName(set, ordinal)
		index := shard
		out = append(out, backupSchedule{
			SourceHost: valkey.PodFQDN(pod, valkey.HeadlessServiceName(in.Name), in.Namespace),
			Shard:      &index,
		})
	}
	return out
}

// pruneShardSchedules deletes the backup CronJobs of the shards from shards up to sets.
// reconcileBackup only knows the schedules it is given, so a shard on its way out would otherwise
// keep dumping members that are about to disappear.
func pruneShardSchedules(ctx context.Context, c client.Client, in instance, shards, sets int32) error {
	for index := shards; index < sets; index++ {
		if err := deleteIfExists(ctx, c, &batchv1.CronJob{
			ObjectMeta: objectMeta(valkey.ShardBackupScheduleName(in.Name, index), in.Namespace, nil),
		}); err != nil {
			return err
		}
	}
	return nil
}

// reportShardBackupRuns summarises the shard schedules. A backup of a cluster is only as recent as
// its oldest shard, so that is the time reported, and a shard that never succeeded clears it.
func reportShardBackupRuns(
	ctx context.Context, c client.Client, in instance, schedules []backupSchedule,
) (*valkeyv1alpha1.BackupStatus, error) {
	if !in.Spec.Backup.Enabled || len(schedules) == 0 {
		return nil, nil
	}

	status := &valkeyv1alpha1.BackupStatus{}
	var missing []string
	for _, name := range backupScheduleNames(in, schedules) {
		var job batchv1.CronJob
		if err := c.Get(ctx, client.ObjectKey{Namespace: in.Namespace, Name: name}, &job); err != nil {
			if apierrors.IsNotFound(err) {
				missing = append(missing, name)
				continue
			}
			return nil, fmt.Errorf("get backup schedule %s: %w", name, err)
		}
		last := job.Status.LastSuccessfulTime
		if last == nil {
			missing = append(missing, name)
			continue
		}
		if status.LastSuccessTime == nil || last.Before(status.LastSuccessTime) {
			status.LastSuccessTime = last
		}
	}

	if len(missing) > 0 {
		status.LastSuccessTime = nil
		status.LastFailureMessage = fmt.Sprintf("no successful snapshot yet for %v", missing)
	}
	return status, nil
}
