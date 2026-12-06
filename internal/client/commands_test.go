// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"slices"
	"testing"
)

// Argument order is the whole point of these tests. A transposed argument on CLUSTER SETSLOT
// assigns the wrong slot to the wrong node, and a wrong SENTINEL subcommand breaks failover
// silently, so every command is pinned to its exact token sequence.
func TestCommands(t *testing.T) {
	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{
			name: "ping",
			got:  cmdPing(),
			want: []string{"PING"},
		},
		{
			name: "info with a section",
			got:  cmdInfo("replication"),
			want: []string{"INFO", "replication"},
		},
		{
			name: "info with several sections",
			got:  cmdInfo("replication", "server", "keyspace"),
			want: []string{"INFO", "replication", "server", "keyspace"},
		},
		{
			name: "info without a section",
			got:  cmdInfo(),
			want: []string{"INFO"},
		},
		{
			name: "info drops an empty section rather than sending a blank argument",
			got:  cmdInfo(""),
			want: []string{"INFO"},
		},
		{
			name: "config get",
			got:  cmdConfigGet("maxmemory"),
			want: []string{"CONFIG", "GET", "maxmemory"},
		},
		{
			name: "config set",
			got:  cmdConfigSet("maxmemory", "1024"),
			want: []string{"CONFIG", "SET", "maxmemory", "1024"},
		},
		{
			name: "replicaof takes host then port",
			got:  cmdReplicaOf("cache-0.cache-headless.data.svc.cluster.local", 6379),
			want: []string{"REPLICAOF", "cache-0.cache-headless.data.svc.cluster.local", "6379"},
		},
		{
			name: "replicaof no one promotes",
			got:  cmdReplicaOfNoOne(),
			want: []string{"REPLICAOF", "NO", "ONE"},
		},
		{
			name: "failover",
			got:  cmdFailover(),
			want: []string{"FAILOVER"},
		},
		{
			name: "cluster info",
			got:  cmdClusterInfo(),
			want: []string{"CLUSTER", "INFO"},
		},
		{
			name: "cluster nodes",
			got:  cmdClusterNodes(),
			want: []string{"CLUSTER", "NODES"},
		},
		{
			name: "cluster myid",
			got:  cmdClusterMyID(),
			want: []string{"CLUSTER", "MYID"},
		},
		{
			name: "cluster meet",
			got:  cmdClusterMeet("10.1.0.2", 6379),
			want: []string{"CLUSTER", "MEET", "10.1.0.2", "6379"},
		},
		{
			name: "cluster replicate",
			got:  cmdClusterReplicate("07c37df"),
			want: []string{"CLUSTER", "REPLICATE", "07c37df"},
		},
		{
			name: "cluster failover runs the coordinated form",
			got:  cmdClusterFailover(),
			want: []string{"CLUSTER", "FAILOVER"},
		},
		{
			name: "cluster forget",
			got:  cmdClusterForget("07c37df"),
			want: []string{"CLUSTER", "FORGET", "07c37df"},
		},
		{
			name: "cluster addslotsrange",
			got:  cmdClusterAddSlotsRange(0, 5460),
			want: []string{"CLUSTER", "ADDSLOTSRANGE", "0", "5460"},
		},
		{
			name: "setslot node assigns the slot last",
			got:  cmdClusterSetSlotNode(5461, "67ed2db"),
			want: []string{"CLUSTER", "SETSLOT", "5461", "NODE", "67ed2db"},
		},
		{
			name: "setslot migrating names the destination",
			got:  cmdClusterSetSlotMigrating(5461, "67ed2db"),
			want: []string{"CLUSTER", "SETSLOT", "5461", "MIGRATING", "67ed2db"},
		},
		{
			name: "setslot importing names the source",
			got:  cmdClusterSetSlotImporting(5461, "07c37df"),
			want: []string{"CLUSTER", "SETSLOT", "5461", "IMPORTING", "07c37df"},
		},
		{
			name: "setslot stable rolls a migration back",
			got:  cmdClusterSetSlotStable(5461),
			want: []string{"CLUSTER", "SETSLOT", "5461", "STABLE"},
		},
		{
			name: "cluster getkeysinslot",
			got:  cmdClusterGetKeysInSlot(5461, 100),
			want: []string{"CLUSTER", "GETKEYSINSLOT", "5461", "100"},
		},
		{
			name: "migrate carries the empty key and database zero",
			got:  cmdMigrateKeys("10.1.0.2", 6379, 5000, "", "", []string{"a", "b"}),
			want: []string{"MIGRATE", "10.1.0.2", "6379", "", "0", "5000", "KEYS", "a", "b"},
		},
		{
			name: "migrate with a user authenticates with auth2 before the keys",
			got:  cmdMigrateKeys("10.1.0.2", 6379, 5000, "admin", "pw", []string{"a", "b"}),
			want: []string{"MIGRATE", "10.1.0.2", "6379", "", "0", "5000", "AUTH2", "admin", "pw", "KEYS", "a", "b"},
		},
		{
			name: "migrate with a password alone authenticates with auth",
			got:  cmdMigrateKeys("10.1.0.2", 6379, 5000, "", "pw", []string{"a"}),
			want: []string{"MIGRATE", "10.1.0.2", "6379", "", "0", "5000", "AUTH", "pw", "KEYS", "a"},
		},
		{
			name: "migrate with a user and no password sends no authentication",
			got:  cmdMigrateKeys("10.1.0.2", 6379, 5000, "admin", "", []string{"a"}),
			want: []string{"MIGRATE", "10.1.0.2", "6379", "", "0", "5000", "KEYS", "a"},
		},
		{
			name: "sentinel primary keeps the protocol spelling",
			got:  cmdSentinelPrimary("cache"),
			want: []string{"SENTINEL", "MASTER", "cache"},
		},
		{
			name: "sentinel primaries lists them",
			got:  cmdSentinelPrimaries(),
			want: []string{"SENTINEL", "MASTERS"},
		},
		{
			name: "sentinel replicas",
			got:  cmdSentinelReplicas("cache"),
			want: []string{"SENTINEL", "REPLICAS", "cache"},
		},
		{
			name: "sentinel sentinels",
			got:  cmdSentinelSentinels("cache"),
			want: []string{"SENTINEL", "SENTINELS", "cache"},
		},
		{
			name: "sentinel monitor ends with the quorum",
			got:  cmdSentinelMonitor("cache", "cache-0.cache-headless.data.svc.cluster.local", 6379, 2),
			want: []string{"SENTINEL", "MONITOR", "cache", "cache-0.cache-headless.data.svc.cluster.local", "6379", "2"},
		},
		{
			name: "sentinel failover",
			got:  cmdSentinelFailover("cache"),
			want: []string{"SENTINEL", "FAILOVER", "cache"},
		},
		{
			name: "acl setuser passes the rules through unchanged",
			got:  cmdACLSetUser("app", []string{"on", ">secret", "~cache:*", "+@read"}),
			want: []string{"ACL", "SETUSER", "app", "on", ">secret", "~cache:*", "+@read"},
		},
		{
			name: "acl setuser without rules",
			got:  cmdACLSetUser("app", nil),
			want: []string{"ACL", "SETUSER", "app"},
		},
		{
			name: "acl deluser",
			got:  cmdACLDelUser("app"),
			want: []string{"ACL", "DELUSER", "app"},
		},
		{
			name: "acl list",
			got:  cmdACLList(),
			want: []string{"ACL", "LIST"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !slices.Equal(tt.got, tt.want) {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func TestMigrateKeysWithNoKeys(t *testing.T) {
	// The KEYS form with no key is a protocol error, so MigrateKeys refuses before it sends
	// anything. A client without a connection proves nothing was sent: a send would panic.
	err := (&Client{}).MigrateKeys(context.Background(), "h", 1, nil)
	if err == nil {
		t.Error("MigrateKeys() accepted an empty key set")
	}
}

func TestACLSetUserDoesNotAliasTheRules(t *testing.T) {
	// append onto the fixed prefix must not write into the caller's slice.
	rules := []string{"on", ">secret"}
	_ = cmdACLSetUser("app", rules)
	if !slices.Equal(rules, []string{"on", ">secret"}) {
		t.Errorf("cmdACLSetUser mutated its argument: %q", rules)
	}
}

func TestMigrateKeysDoesNotAliasTheKeys(t *testing.T) {
	keys := []string{"a", "b"}
	_ = cmdMigrateKeys("10.1.0.2", 6379, 5000, "admin", "pw", keys)
	if !slices.Equal(keys, []string{"a", "b"}) {
		t.Errorf("cmdMigrateKeys mutated its argument: %q", keys)
	}
}
