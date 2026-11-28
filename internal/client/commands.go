// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

// Package client speaks the Valkey admin protocol to one member. It is the only place in the
// operator that talks to Valkey itself; everything else works on Kubernetes objects.
//
// Command construction is separate from execution so the argument order of every admin command is
// asserted in a unit test. A transposed argument on CLUSTER SETSLOT moves the wrong slot, and that
// is not something to find out against a live cluster.
package client

import "strconv"

// Commands the operator sends. Each returns the exact token sequence, which keeps the risky part
// of this package pure and testable.

func cmdPing() []string { return []string{"PING"} }

// cmdInfo asks for the named sections, or for the default set when none is named. INFO has taken
// several sections since the 7 line, which both the 8 and the 9 line descend from, so the operator
// reads the replication, server and keyspace facts it needs in one round trip.
func cmdInfo(sections ...string) []string {
	out := []string{"INFO"}
	for _, section := range sections {
		if section == "" {
			continue
		}
		out = append(out, section)
	}
	return out
}

func cmdBGSave() []string { return []string{"BGSAVE"} }

func cmdConfigGet(parameter string) []string {
	return []string{"CONFIG", "GET", parameter}
}

func cmdConfigSet(parameter, value string) []string {
	return []string{"CONFIG", "SET", parameter, value}
}

// Replication.

// cmdReplicaOf points a member at a primary. The host has to be the member's fully qualified DNS
// name, because a short name resolves differently depending on the namespace of the pod resolving
// it.
func cmdReplicaOf(host string, port int) []string {
	return []string{"REPLICAOF", host, strconv.Itoa(port)}
}

// cmdReplicaOfNoOne promotes a member to primary.
func cmdReplicaOfNoOne() []string {
	return []string{"REPLICAOF", "NO", "ONE"}
}

// cmdFailover asks a primary to hand over to a replica, waiting for the replica to catch up
// first. This is the coordinated path used during an upgrade.
func cmdFailover() []string { return []string{"FAILOVER"} }

// cmdFailoverTo targets one replica instead of letting the primary choose.
func cmdFailoverTo(host string, port int) []string {
	return []string{"FAILOVER", "TO", host, strconv.Itoa(port)}
}

// cmdFailoverAbort cancels a failover that has not completed.
func cmdFailoverAbort() []string { return []string{"FAILOVER", "ABORT"} }

// Cluster.

func cmdClusterInfo() []string  { return []string{"CLUSTER", "INFO"} }
func cmdClusterNodes() []string { return []string{"CLUSTER", "NODES"} }
func cmdClusterMyID() []string  { return []string{"CLUSTER", "MYID"} }

func cmdClusterMeet(host string, port int) []string {
	return []string{"CLUSTER", "MEET", host, strconv.Itoa(port)}
}

func cmdClusterForget(nodeID string) []string {
	return []string{"CLUSTER", "FORGET", nodeID}
}

func cmdClusterReplicate(primaryID string) []string {
	return []string{"CLUSTER", "REPLICATE", primaryID}
}

// cmdClusterAddSlotsRange claims an inclusive slot range. The range form exists so claiming a
// third of the keyspace is one command instead of 5461.
func cmdClusterAddSlotsRange(from, to int) []string {
	return []string{"CLUSTER", "ADDSLOTSRANGE", strconv.Itoa(from), strconv.Itoa(to)}
}

func cmdClusterDelSlotsRange(from, to int) []string {
	return []string{"CLUSTER", "DELSLOTSRANGE", strconv.Itoa(from), strconv.Itoa(to)}
}

// cmdClusterSetSlotNode assigns a slot to a node, which is the last step of migrating it.
func cmdClusterSetSlotNode(slot int, nodeID string) []string {
	return []string{"CLUSTER", "SETSLOT", strconv.Itoa(slot), "NODE", nodeID}
}

// cmdClusterSetSlotMigrating marks a slot as leaving this node, to be run on the source.
func cmdClusterSetSlotMigrating(slot int, destinationID string) []string {
	return []string{"CLUSTER", "SETSLOT", strconv.Itoa(slot), "MIGRATING", destinationID}
}

// cmdClusterSetSlotImporting marks a slot as arriving, to be run on the destination.
func cmdClusterSetSlotImporting(slot int, sourceID string) []string {
	return []string{"CLUSTER", "SETSLOT", strconv.Itoa(slot), "IMPORTING", sourceID}
}

// cmdClusterSetSlotStable clears an importing or migrating mark, which is how a half finished
// migration is rolled back.
func cmdClusterSetSlotStable(slot int) []string {
	return []string{"CLUSTER", "SETSLOT", strconv.Itoa(slot), "STABLE"}
}

func cmdClusterCountKeysInSlot(slot int) []string {
	return []string{"CLUSTER", "COUNTKEYSINSLOT", strconv.Itoa(slot)}
}

func cmdClusterGetKeysInSlot(slot, count int) []string {
	return []string{"CLUSTER", "GETKEYSINSLOT", strconv.Itoa(slot), strconv.Itoa(count)}
}

// cmdClusterFailover is the cluster mode failover, distinct from the replication FAILOVER.
func cmdClusterFailover() []string {
	return []string{"CLUSTER", "FAILOVER"}
}

// cmdMigrateKeys moves keys of one slot to another node. The empty key argument is required by the
// protocol when the KEYS form is used, and db 0 is the only database a cluster has.
func cmdMigrateKeys(host string, port int, timeoutMillis int, keys []string) []string {
	cmd := []string{"MIGRATE", host, strconv.Itoa(port), "", "0", strconv.Itoa(timeoutMillis), "KEYS"}
	return append(cmd, keys...)
}

// Sentinel.

// cmdSentinelPrimary queries one monitored primary. The subcommand keeps the historical MASTER
// spelling even though the Valkey documentation speaks of primaries throughout, so the protocol
// name is used here and the Go name says what it means.
func cmdSentinelPrimary(name string) []string {
	return []string{"SENTINEL", "MASTER", name}
}

// cmdSentinelPrimaries lists every monitored primary, which is how the operator finds a stale
// monitor entry left behind by a deleted resource.
func cmdSentinelPrimaries() []string {
	return []string{"SENTINEL", "MASTERS"}
}

func cmdSentinelReplicas(name string) []string {
	return []string{"SENTINEL", "REPLICAS", name}
}

func cmdSentinelSentinels(name string) []string {
	return []string{"SENTINEL", "SENTINELS", name}
}

func cmdSentinelMonitor(name, host string, port int, quorum int) []string {
	return []string{"SENTINEL", "MONITOR", name, host, strconv.Itoa(port), strconv.Itoa(quorum)}
}

func cmdSentinelRemove(name string) []string {
	return []string{"SENTINEL", "REMOVE", name}
}

func cmdSentinelSet(name, option, value string) []string {
	return []string{"SENTINEL", "SET", name, option, value}
}

func cmdSentinelFailover(name string) []string {
	return []string{"SENTINEL", "FAILOVER", name}
}

// ACL.

// cmdACLSetUser applies a user definition. The rules are passed through unchanged, so the upstream
// ACL syntax applies and the operator does not invent a dialect of its own.
func cmdACLSetUser(username string, rules []string) []string {
	cmd := []string{"ACL", "SETUSER", username}
	return append(cmd, rules...)
}

func cmdACLDelUser(username string) []string {
	return []string{"ACL", "DELUSER", username}
}

func cmdACLList() []string { return []string{"ACL", "LIST"} }

// cmdACLLoad reloads the ACL file. Required after the operator rewrites it, because Valkey does
// not watch the file.
func cmdACLLoad() []string { return []string{"ACL", "LOAD"} }

// cmdACLSave persists the in memory ACL to the ACL file.
func cmdACLSave() []string { return []string{"ACL", "SAVE"} }
