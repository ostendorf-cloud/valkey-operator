// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// fakeMember is what one member pretends to be.
type fakeMember struct {
	Replication valkey.Replication
	// DialError makes the member unreachable.
	DialError error
	// InfoError makes it answer the connection but fail the command.
	InfoError error
	// Nodes and ClusterState answer the cluster commands.
	Nodes        []valkey.Node
	ClusterState valkey.ClusterState
	NodeID       string
	// SentinelView is what a sentinel answers for SENTINEL MASTER.
	SentinelView  valkey.SentinelPrimary
	SentinelError error
	// SentinelFailoverError fails SENTINEL FAILOVER alone, while SENTINEL MASTER still answers.
	SentinelFailoverError error
	// PingError makes the process answer the dial but fail a PING.
	PingError error
	// MigratingError makes SETSLOT MIGRATING fail, to exercise the rollback.
	MigratingError error
	// ACLError makes the ACL commands fail on this member alone.
	ACLError error
	// KeysBySlot are the keys a slot still holds, drained as they are migrated.
	KeysBySlot map[int][]string
}

// fakeCluster is a set of members addressed by host, plus a record of what the reconciler did to
// them. The recording is the point: a failover is only correct if it happened in the right order
// and to the right member.
type fakeCluster struct {
	mu      sync.Mutex
	members map[string]*fakeMember

	Promoted   []string
	Followed   []string
	FailedOver []string
	// SentinelFailovers records which sentinel was asked to move the primary, which is a
	// different thing from FailedOver: that one is the handover done on the member itself.
	SentinelFailovers []string
	Monitored         []string
	Met               []string
	SlotsAdded        []string
	Replicated        []string
	// ClusterFailedOver records the replicas asked to take over their primary.
	ClusterFailedOver []string
	Forgotten         []string
	SlotOps           []string
	Migrated          []string
	ACLUsers          []string
	ACLRules          []string
	ACLDeleted        []string
	Closed            int
	Pings             int
}

func newFakeCluster() *fakeCluster {
	return &fakeCluster{members: map[string]*fakeMember{}}
}

// set registers a member under the pod name it answers for.
func (f *fakeCluster) set(pod string, member *fakeMember) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[pod] = member
}

// dialer returns a dialer that resolves a host back to its pod name.
func (f *fakeCluster) dialer() dialer {
	return func(opts dialOptions) (admin, error) {
		pod := podFromFQDN(opts.Host)

		f.mu.Lock()
		member, ok := f.members[pod]
		f.mu.Unlock()

		if !ok {
			return nil, fmt.Errorf("no fake member for %q", pod)
		}
		if member.DialError != nil {
			return nil, member.DialError
		}
		return &fakeAdmin{cluster: f, pod: pod, member: member}, nil
	}
}

// podFromFQDN takes the first label of a pod FQDN, which is the pod name.
func podFromFQDN(host string) string {
	for i := range len(host) {
		if host[i] == '.' {
			return host[:i]
		}
	}
	return host
}

type fakeAdmin struct {
	cluster *fakeCluster
	pod     string
	member  *fakeMember
}

func (a *fakeAdmin) Ping(context.Context) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Pings++
	return a.member.PingError
}

func (a *fakeAdmin) SentinelPrimary(context.Context, string) (valkey.SentinelPrimary, error) {
	if a.member.SentinelError != nil {
		return valkey.SentinelPrimary{}, a.member.SentinelError
	}
	return a.member.SentinelView, nil
}

func (a *fakeAdmin) SentinelMonitor(_ context.Context, group, host string, _, _ int) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Monitored = append(a.cluster.Monitored, a.pod+":"+group+"->"+podFromFQDN(host))
	return nil
}

func (a *fakeAdmin) SentinelFailover(_ context.Context, group string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	if a.member.SentinelError != nil {
		return a.member.SentinelError
	}
	if a.member.SentinelFailoverError != nil {
		return a.member.SentinelFailoverError
	}
	a.cluster.SentinelFailovers = append(a.cluster.SentinelFailovers, a.pod+":"+group)
	return nil
}

func (a *fakeAdmin) Replication(context.Context) (valkey.Replication, error) {
	if a.member.InfoError != nil {
		return valkey.Replication{}, a.member.InfoError
	}
	return a.member.Replication, nil
}

func (a *fakeAdmin) Promote(context.Context) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Promoted = append(a.cluster.Promoted, a.pod)
	a.member.Replication.Role = valkey.RolePrimary
	a.member.Replication.LinkUp = true
	return nil
}

func (a *fakeAdmin) FollowPrimary(_ context.Context, host string, _ int) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Followed = append(a.cluster.Followed, a.pod+"->"+podFromFQDN(host))
	a.member.Replication.Role = valkey.RoleReplica
	a.member.Replication.PrimaryHost = host
	a.member.Replication.LinkUp = true
	return nil
}

func (a *fakeAdmin) Failover(context.Context) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.FailedOver = append(a.cluster.FailedOver, a.pod)
	return nil
}

func (a *fakeAdmin) ClusterState(context.Context) (valkey.ClusterState, error) {
	return a.member.ClusterState, nil
}

func (a *fakeAdmin) ClusterNodes(context.Context) ([]valkey.Node, error) {
	return a.member.Nodes, nil
}

func (a *fakeAdmin) ClusterMyID(context.Context) (string, error) {
	if a.member.NodeID == "" {
		return "", fmt.Errorf("no node id for %s", a.pod)
	}
	return a.member.NodeID, nil
}

func (a *fakeAdmin) ClusterMeet(_ context.Context, host string, _ int) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	// The address is recorded as given: CLUSTER MEET only accepts an ip, so what the operator
	// passes is part of what this has to assert.
	a.cluster.Met = append(a.cluster.Met, a.pod+"->"+host)
	return nil
}

func (a *fakeAdmin) ClusterAddSlots(_ context.Context, slots valkey.SlotRange) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.SlotsAdded = append(a.cluster.SlotsAdded,
		fmt.Sprintf("%s:%d-%d", a.pod, slots.From, slots.To))
	return nil
}

func (a *fakeAdmin) ClusterReplicate(_ context.Context, primaryID string) error {
	// Answered out of this member's own table, like the real command: a node it has not been
	// introduced to yet is refused with "Unknown node", which is what the caller has to tell
	// apart from a failure.
	known := false
	for _, node := range a.member.Nodes {
		if node.ID == primaryID {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("CLUSTER REPLICATE on %s: Unknown node %s", a.pod, primaryID)
	}

	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Replicated = append(a.cluster.Replicated, a.pod+"->"+primaryID)
	return nil
}

func (a *fakeAdmin) ClusterFailover(context.Context) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.ClusterFailedOver = append(a.cluster.ClusterFailedOver, a.pod)
	return nil
}

func (a *fakeAdmin) ClusterForget(_ context.Context, nodeID string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Forgotten = append(a.cluster.Forgotten, a.pod+"->"+nodeID)
	return nil
}

func (a *fakeAdmin) ClusterSetSlotImporting(_ context.Context, slot int, sourceID string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.SlotOps = append(a.cluster.SlotOps,
		fmt.Sprintf("%s:importing:%d:%s", a.pod, slot, sourceID))
	return nil
}

func (a *fakeAdmin) ClusterSetSlotMigrating(_ context.Context, slot int, destinationID string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	if a.member.MigratingError != nil {
		return a.member.MigratingError
	}
	a.cluster.SlotOps = append(a.cluster.SlotOps,
		fmt.Sprintf("%s:migrating:%d:%s", a.pod, slot, destinationID))
	return nil
}

func (a *fakeAdmin) ClusterSetSlotNode(_ context.Context, slot int, nodeID string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.SlotOps = append(a.cluster.SlotOps,
		fmt.Sprintf("%s:node:%d:%s", a.pod, slot, nodeID))
	return nil
}

func (a *fakeAdmin) ClusterSetSlotStable(_ context.Context, slot int) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.SlotOps = append(a.cluster.SlotOps, fmt.Sprintf("%s:stable:%d", a.pod, slot))
	return nil
}

func (a *fakeAdmin) KeysInSlot(_ context.Context, slot, count int) ([]string, error) {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()

	keys := a.member.KeysBySlot[slot]
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keys) > count {
		keys = keys[:count]
	}
	// Handed out once, as a real slot empties as it is migrated.
	a.member.KeysBySlot[slot] = a.member.KeysBySlot[slot][len(keys):]
	return keys, nil
}

func (a *fakeAdmin) MigrateKeys(_ context.Context, host string, _ int, keys []string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Migrated = append(a.cluster.Migrated,
		fmt.Sprintf("%s->%s:%d", a.pod, podFromFQDN(host), len(keys)))
	return nil
}

func (a *fakeAdmin) ACLSetUser(_ context.Context, username string, rules []string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	if a.member.ACLError != nil {
		return a.member.ACLError
	}
	a.cluster.ACLUsers = append(a.cluster.ACLUsers, a.pod+":"+username)
	a.cluster.ACLRules = append(a.cluster.ACLRules, strings.Join(rules, " "))
	return nil
}

func (a *fakeAdmin) ACLDelUser(_ context.Context, username string) error {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	if a.member.ACLError != nil {
		return a.member.ACLError
	}
	a.cluster.ACLDeleted = append(a.cluster.ACLDeleted, a.pod+":"+username)
	return nil
}

func (a *fakeAdmin) Close() {
	a.cluster.mu.Lock()
	defer a.cluster.mu.Unlock()
	a.cluster.Closed++
}

// primary and replica build the common member shapes.
func primary(offset int64, version string) *fakeMember {
	return &fakeMember{Replication: valkey.Replication{
		Role:    valkey.RolePrimary,
		LinkUp:  true,
		Offset:  offset,
		Version: version,
	}}
}

// withData gives a member keys, which is what separates a primary that has served writes from one
// that only ever came up.
func withData(member *fakeMember, keys int64) *fakeMember {
	member.Replication.Keys = keys
	return member
}

// withReplicas gives a primary attached replicas, which means it has already been part of a formed
// topology.
func withReplicas(member *fakeMember, attached int) *fakeMember {
	member.Replication.ConnectedReplicas = attached
	return member
}

func replica(primaryHost string, offset int64, linkUp bool, version string) *fakeMember {
	return &fakeMember{Replication: valkey.Replication{
		Role:        valkey.RoleReplica,
		PrimaryHost: primaryHost,
		LinkUp:      linkUp,
		Offset:      offset,
		Version:     version,
	}}
}
