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

// Cluster.

func cmdClusterInfo() []string  { return []string{"CLUSTER", "INFO"} }
func cmdClusterNodes() []string { return []string{"CLUSTER", "NODES"} }
func cmdClusterMyID() []string  { return []string{"CLUSTER", "MYID"} }

func cmdClusterMeet(host string, port int) []string {
	return []string{"CLUSTER", "MEET", host, strconv.Itoa(port)}
}

func cmdClusterReplicate(primaryID string) []string {
	return []string{"CLUSTER", "REPLICATE", primaryID}
}

// cmdClusterFailover is run on a replica and takes over its primary's slots. Without an option it
// is the coordinated form: the primary stops its clients until the replica has caught up, so no
// acknowledged write is lost. It can only be sent to a replica, per the CLUSTER FAILOVER
// documentation. A cluster uses this command and not FAILOVER, because the FAILOVER documentation
// calls FAILOVER analogous to CLUSTER FAILOVER for non-clustered Valkey. That page does not say
// FAILOVER is refused in cluster mode, so no claim is made about it here. Not checked against a
// running server.
func cmdClusterFailover() []string { return []string{"CLUSTER", "FAILOVER"} }

// cmdClusterForget drops a node from this node's table. The documentation of CLUSTER FORGET says
// the node is also banned for 60 seconds, so gossip from the others does not add it back before
// they have been told too.
func cmdClusterForget(nodeID string) []string {
	return []string{"CLUSTER", "FORGET", nodeID}
}

// cmdClusterAddSlotsRange claims an inclusive slot range. The range form exists so claiming a
// third of the keyspace is one command instead of 5461.
func cmdClusterAddSlotsRange(from, to int) []string {
	return []string{"CLUSTER", "ADDSLOTSRANGE", strconv.Itoa(from), strconv.Itoa(to)}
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

func cmdClusterGetKeysInSlot(slot, count int) []string {
	return []string{"CLUSTER", "GETKEYSINSLOT", strconv.Itoa(slot), strconv.Itoa(count)}
}

// cmdMigrateKeys moves keys of one slot to another node. The empty key argument is required by the
// protocol when the KEYS form is used, and db 0 is the only database a cluster has.
//
// The destination is authenticated with the credentials given: AUTH2 username password for a named
// user, AUTH password for a password alone, nothing for an empty password. Both options sit after
// the timeout and before KEYS, the order of the MIGRATE grammar in the command table that the
// valkey-go builder is generated from (migrate: timeout, COPY, REPLACE, AUTH or AUTH2, KEYS).
func cmdMigrateKeys(host string, port int, timeoutMillis int, username, password string, keys []string) []string {
	cmd := []string{"MIGRATE", host, strconv.Itoa(port), "", "0", strconv.Itoa(timeoutMillis)}
	switch {
	case password != "" && username != "":
		cmd = append(cmd, "AUTH2", username, password)
	case password != "":
		cmd = append(cmd, "AUTH", password)
	}
	cmd = append(cmd, "KEYS")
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
