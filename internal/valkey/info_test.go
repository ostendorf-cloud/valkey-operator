// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"slices"
	"testing"
)

func TestNormaliseRole(t *testing.T) {
	tests := map[string]Role{
		"primary":  RolePrimary,
		"master":   RolePrimary,
		"MASTER":   RolePrimary,
		" master":  RolePrimary,
		"replica":  RoleReplica,
		"slave":    RoleReplica,
		"":         RoleUnknown,
		"sentinel": RoleUnknown,
	}

	for raw, want := range tests {
		t.Run(raw, func(t *testing.T) {
			if got := NormaliseRole(raw); got != want {
				t.Errorf("NormaliseRole(%q) = %q, want %q", raw, got, want)
			}
		})
	}
}

func TestParseInfoIgnoresSectionsAndHandlesCRLF(t *testing.T) {
	raw := "# Server\r\nvalkey_version:9.1.0\r\n\r\n# Replication\r\nrole:master\r\nconnected_slaves:2\r\n"

	fields := ParseInfo(raw)
	want := map[string]string{
		"valkey_version":   "9.1.0",
		"role":             "master",
		"connected_slaves": "2",
	}

	if len(fields) != len(want) {
		t.Fatalf("ParseInfo() = %v, want %v", fields, want)
	}
	for key, value := range want {
		if fields[key] != value {
			t.Errorf("field %q = %q, want %q", key, fields[key], value)
		}
	}
}

func TestParseReplicationPrimary(t *testing.T) {
	raw := `# Server
valkey_version:9.1.0
# Replication
role:master
connected_slaves:2
master_repl_offset:5570
`

	got := ParseReplication(raw)

	if got.Role != RolePrimary {
		t.Errorf("Role = %q, want %q", got.Role, RolePrimary)
	}
	if got.ConnectedReplicas != 2 {
		t.Errorf("ConnectedReplicas = %d, want 2", got.ConnectedReplicas)
	}
	if got.Offset != 5570 {
		t.Errorf("Offset = %d, want 5570", got.Offset)
	}
	if got.Version != "9.1.0" {
		t.Errorf("Version = %q, want %q", got.Version, "9.1.0")
	}
	// A primary has no upstream link, so reporting it as down would make readiness wrong.
	if !got.LinkUp {
		t.Error("LinkUp = false, want true for a primary")
	}
}

func TestParseReplicationKeys(t *testing.T) {
	// The key count is what tells a set that was never formed, where pointing a member at a
	// primary loses nothing, apart from one whose members disagree and both hold data.
	tests := []struct {
		name string
		raw  string
		want int64
	}{
		{
			name: "every database counts",
			raw: `# Replication
role:master
# Keyspace
db0:keys=3,expires=0,avg_ttl=0
db5:keys=7,expires=2,avg_ttl=0
`,
			want: 10,
		},
		{
			name: "an empty instance has no keyspace lines at all",
			raw: `# Replication
role:master
# Keyspace
`,
			want: 0,
		},
		{
			name: "a field that only looks like a database is ignored",
			raw: `# Replication
role:master
db_num:16
dbfilename:dump.rdb
`,
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseReplication(tt.raw).Keys; got != tt.want {
				t.Errorf("Keys = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseReplicationReplica(t *testing.T) {
	raw := `# Replication
role:slave
master_host:cache-0.cache-headless.data.svc.cluster.local
master_port:6379
master_link_status:up
slave_repl_offset:5570
`

	got := ParseReplication(raw)

	if got.Role != RoleReplica {
		t.Errorf("Role = %q, want %q", got.Role, RoleReplica)
	}
	if got.PrimaryHost != "cache-0.cache-headless.data.svc.cluster.local" {
		t.Errorf("PrimaryHost = %q", got.PrimaryHost)
	}
	if got.PrimaryPort != 6379 {
		t.Errorf("PrimaryPort = %d, want 6379", got.PrimaryPort)
	}
	if !got.LinkUp {
		t.Error("LinkUp = false, want true")
	}
	if got.Offset != 5570 {
		t.Errorf("Offset = %d, want 5570", got.Offset)
	}
}

func TestParseReplicationReplicaWithLinkDown(t *testing.T) {
	// A replica whose link is down serves stale data. Readiness depends on this being reported
	// correctly, not on the process merely answering.
	raw := "# Replication\nrole:replica\nprimary_link_status:down\n"

	if got := ParseReplication(raw); got.LinkUp {
		t.Error("LinkUp = true, want false when the link is down")
	}
}

func TestParseReplicationAcceptsNewFieldNames(t *testing.T) {
	raw := `# Replication
role:primary
connected_replicas:3
primary_repl_offset:42
`

	got := ParseReplication(raw)
	if got.Role != RolePrimary {
		t.Errorf("Role = %q, want %q", got.Role, RolePrimary)
	}
	if got.ConnectedReplicas != 3 {
		t.Errorf("ConnectedReplicas = %d, want 3", got.ConnectedReplicas)
	}
	if got.Offset != 42 {
		t.Errorf("Offset = %d, want 42", got.Offset)
	}
}

func TestParseClusterInfo(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		want         ClusterState
		wantComplete bool
	}{
		{
			name: "healthy full cluster",
			raw:  "cluster_state:ok\ncluster_slots_assigned:16384\ncluster_known_nodes:6\ncluster_size:3\n",
			want: ClusterState{OK: true, SlotsAssigned: 16384, KnownNodes: 6, Size: 3},

			wantComplete: true,
		},
		{
			name:         "missing slots is not complete",
			raw:          "cluster_state:ok\ncluster_slots_assigned:16000\ncluster_known_nodes:6\ncluster_size:3\n",
			want:         ClusterState{OK: true, SlotsAssigned: 16000, KnownNodes: 6, Size: 3},
			wantComplete: false,
		},
		{
			name:         "state down is not complete even with every slot assigned",
			raw:          "cluster_state:fail\ncluster_slots_assigned:16384\ncluster_known_nodes:6\ncluster_size:3\n",
			want:         ClusterState{OK: false, SlotsAssigned: 16384, KnownNodes: 6, Size: 3},
			wantComplete: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseClusterInfo(tt.raw)
			if got != tt.want {
				t.Errorf("ParseClusterInfo() = %+v, want %+v", got, tt.want)
			}
			if got.Complete() != tt.wantComplete {
				t.Errorf("Complete() = %v, want %v", got.Complete(), tt.wantComplete)
			}
		})
	}
}

// A three shard cluster with one replica each, as CLUSTER NODES reports it.
const clusterNodesFixture = `07c37df 10.1.0.1:6379@16379,cache-shard-0-0 myself,master - 0 1760000000000 1 connected 0-5460
67ed2db 10.1.0.2:6379@16379,cache-shard-1-0 master - 0 1760000000001 2 connected 5461-10922
292f8b3 10.1.0.3:6379@16379,cache-shard-2-0 master - 0 1760000000002 3 connected 10923-16383
6ec2392 10.1.0.4:6379@16379,cache-shard-0-1 slave 07c37df 0 1760000000003 1 connected
824fe11 10.1.0.5:6379@16379,cache-shard-1-1 slave 67ed2db 0 1760000000004 2 connected
f093c80 10.1.0.6:6379@16379,cache-shard-2-1 slave 292f8b3 0 1760000000005 3 connected
`

func TestParseClusterNodes(t *testing.T) {
	nodes, err := ParseClusterNodes(clusterNodesFixture)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}

	if len(nodes) != 6 {
		t.Fatalf("got %d nodes, want 6", len(nodes))
	}

	if got := AssignedSlots(nodes); got != TotalSlots {
		t.Errorf("AssignedSlots() = %d, want %d", got, TotalSlots)
	}
	if got := len(Primaries(nodes)); got != 3 {
		t.Errorf("got %d primaries, want 3", got)
	}
	if ReshardInFlight(nodes) {
		t.Error("ReshardInFlight() = true, want false for a settled cluster")
	}

	first := nodes[0]
	if !first.Myself {
		t.Error("the first node should be marked myself")
	}
	if first.Role != RolePrimary {
		t.Errorf("Role = %q, want %q", first.Role, RolePrimary)
	}
	if first.Host != "10.1.0.1" || first.Port != 6379 {
		t.Errorf("address = %s:%d, want 10.1.0.1:6379", first.Host, first.Port)
	}
	if first.PrimaryID != "" {
		t.Errorf("PrimaryID = %q, want empty for a primary", first.PrimaryID)
	}
	if !first.LinkUp {
		t.Error("LinkUp = false, want true")
	}
	if len(first.Slots) != 1 || first.Slots[0] != (SlotRange{From: 0, To: 5460}) {
		t.Errorf("Slots = %+v, want one range 0-5460", first.Slots)
	}

	replica := nodes[3]
	if replica.Role != RoleReplica {
		t.Errorf("Role = %q, want %q", replica.Role, RoleReplica)
	}
	if replica.PrimaryID != "07c37df" {
		t.Errorf("PrimaryID = %q, want %q", replica.PrimaryID, "07c37df")
	}
	if len(replica.Slots) != 0 {
		t.Errorf("a replica should serve no slots, got %+v", replica.Slots)
	}
}

func TestParseClusterNodesOpenSlots(t *testing.T) {
	// The CLUSTER NODES documentation: [slot->-target] for a migrating slot and [slot-<-source]
	// for an importing one, on the myself line.
	raw := `07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 0-5460 [93->-67ed2db] [5470-<-292f8b3]
67ed2db 10.1.0.2:6379@16379 master - 0 1 2 connected 5461-10922
`

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}

	want := []OpenSlot{
		{Slot: 93, Peer: "67ed2db"},
		{Slot: 5470, Peer: "292f8b3", Importing: true},
	}
	if !slices.Equal(nodes[0].Open, want) {
		t.Errorf("Open = %+v, want %+v", nodes[0].Open, want)
	}
	if len(nodes[1].Open) != 0 {
		t.Errorf("peer Open = %+v, want none", nodes[1].Open)
	}

	for _, bad := range []string{"[93]", "[x->-67ed2db]", "[93->-]"} {
		line := "07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 0-5460 " + bad + "\n"
		if _, err := ParseClusterNodes(line); err == nil {
			t.Errorf("ParseClusterNodes(%q) = nil, want an error", bad)
		}
	}
}

func TestParseClusterNodesDetectsMigration(t *testing.T) {
	// A slot being imported or migrated means a reshard is in flight. Starting a second one
	// would move the same data twice.
	raw := `07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 0-5460 [5461-<-67ed2db]
67ed2db 10.1.0.2:6379@16379 master - 0 1 2 connected 5462-10922
`

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}
	if !ReshardInFlight(nodes) {
		t.Error("ReshardInFlight() = false, want true while a slot is migrating")
	}
	// The migration marker must not be counted as a served slot range.
	if len(nodes[0].Slots) != 1 {
		t.Errorf("Slots = %+v, want only the connected range", nodes[0].Slots)
	}
}

func TestParseClusterNodesSingleSlot(t *testing.T) {
	raw := "07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 42\n"

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}
	if got := nodes[0].Slots[0]; got != (SlotRange{From: 42, To: 42}) {
		t.Errorf("Slots[0] = %+v, want 42-42", got)
	}
	if got := AssignedSlots(nodes); got != 1 {
		t.Errorf("AssignedSlots() = %d, want 1", got)
	}
}

func TestParseClusterNodesMarksFailing(t *testing.T) {
	raw := "67ed2db 10.1.0.2:6379@16379 master,fail - 0 1 2 disconnected\n"

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}
	if !nodes[0].Failing {
		t.Error("Failing = false, want true")
	}
	if !nodes[0].Failed {
		t.Error("Failed = false, want true for the fail flag")
	}
	if nodes[0].LinkUp {
		t.Error("LinkUp = true, want false for a disconnected node")
	}
}

func TestParseClusterNodesSeparatesSuspectedFromFailed(t *testing.T) {
	raw := "67ed2db 10.1.0.2:6379@16379 master,fail? - 0 1 2 disconnected\n"

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}
	if !nodes[0].Failing {
		t.Error("Failing = false, want true for fail?")
	}
	if nodes[0].Failed {
		t.Error("Failed = true, want false: fail? is not confirmed")
	}
}

func TestParseClusterNodesMarksAHandshake(t *testing.T) {
	// A node being introduced appears under a random id, so only the address identifies it. An
	// operator that cannot see this state meets the node again and restarts the introduction.
	raw := "f4a1c9b 10.1.0.3:6379@16379 handshake - 0 0 0 disconnected\n"

	nodes, err := ParseClusterNodes(raw)
	if err != nil {
		t.Fatalf("ParseClusterNodes() unexpected error: %v", err)
	}
	if !nodes[0].Handshake {
		t.Error("Handshake = false, want true")
	}
	if nodes[0].Host != "10.1.0.3" {
		t.Errorf("Host = %q, want 10.1.0.3", nodes[0].Host)
	}
	if nodes[0].Role != RoleUnknown {
		t.Errorf("Role = %q, want %q: a handshake entry carries no role yet", nodes[0].Role, RoleUnknown)
	}
}

func TestParseClusterNodesRejectsMalformedLines(t *testing.T) {
	// Skipping a line would make the operator believe slots are unassigned and start moving
	// data, so a malformed reply has to be an error.
	tests := map[string]string{
		"too few fields": "07c37df 10.1.0.1:6379@16379 myself,master - 0 1\n",
		"no port":        "07c37df 10.1.0.1 myself,master - 0 1 1 connected 0-5460\n",
		"bad port":       "07c37df 10.1.0.1:abc@16379 myself,master - 0 1 1 connected 0-5460\n",
		"bad slot":       "07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected x-5460\n",
		"reversed range": "07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 5460-0\n",
	}

	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseClusterNodes(raw); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}

func TestSlotRangeCount(t *testing.T) {
	tests := []struct {
		slots SlotRange
		want  int
	}{
		{slots: SlotRange{From: 0, To: 0}, want: 1},
		{slots: SlotRange{From: 0, To: 5460}, want: 5461},
		{slots: SlotRange{From: 10923, To: 16383}, want: 5461},
	}

	for _, tt := range tests {
		if got := tt.slots.Count(); got != tt.want {
			t.Errorf("SlotRange%+v.Count() = %d, want %d", tt.slots, got, tt.want)
		}
	}
}
