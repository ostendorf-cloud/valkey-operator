// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"strconv"
	"strings"
)

// Role is what a member reports about itself. Valkey still answers with the historical master and
// slave wording in places, so both spellings are accepted and normalised here rather than in every
// caller.
type Role string

const (
	// RolePrimary accepts writes.
	RolePrimary Role = "primary"
	// RoleReplica replicates from a primary.
	RoleReplica Role = "replica"
	// RoleUnknown is a member that did not report a role we understand.
	RoleUnknown Role = "unknown"
)

// NormaliseRole maps every spelling Valkey uses onto a Role.
func NormaliseRole(raw string) Role {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "primary", "master":
		return RolePrimary
	case "replica", "slave":
		return RoleReplica
	default:
		return RoleUnknown
	}
}

// ParseInfo turns an INFO reply into its fields. Section headers and blank lines are dropped, and
// both line endings are accepted because the reply uses CRLF while a captured fixture often does
// not.
func ParseInfo(raw string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return fields
}

// Replication is the replication state of one member, as it reports it.
type Replication struct {
	// Role the member believes it has.
	Role Role
	// PrimaryHost and PrimaryPort are set on a replica.
	PrimaryHost string
	PrimaryPort int
	// LinkUp is whether a replica currently has its primary connection. A replica with the link
	// down is serving stale data, which is why readiness has to look at this and not only at the
	// process answering.
	LinkUp bool
	// ConnectedReplicas is how many replicas a primary currently has attached.
	ConnectedReplicas int
	// Offset is the replication offset, used to tell how far behind a replica is.
	Offset int64
	// Keys is how many keys the member holds across its databases, read from the keyspace
	// section. Zero means nothing would be lost by pointing this member at a primary, which is
	// what tells a set that was never formed apart from one whose members disagree.
	Keys int64
	// Version is the Valkey version the process runs, which during an upgrade differs from the
	// spec.
	Version string
}

// ParseReplication reads the replication and server fields of an INFO reply.
func ParseReplication(raw string) Replication {
	fields := ParseInfo(raw)

	r := Replication{
		Role:    NormaliseRole(fields["role"]),
		Version: fields["valkey_version"],
	}
	if r.Version == "" {
		// A Redis compatible build reports the field under its old name.
		r.Version = fields["redis_version"]
	}

	switch r.Role {
	case RolePrimary:
		r.ConnectedReplicas = atoiOrZero(fields["connected_slaves"])
		if v, ok := fields["connected_replicas"]; ok {
			r.ConnectedReplicas = atoiOrZero(v)
		}
		r.Offset = atoi64OrZero(firstNonEmpty(fields["master_repl_offset"], fields["primary_repl_offset"]))
		// A primary has no link of its own to report.
		r.LinkUp = true
	case RoleReplica:
		r.PrimaryHost = firstNonEmpty(fields["master_host"], fields["primary_host"])
		r.PrimaryPort = atoiOrZero(firstNonEmpty(fields["master_port"], fields["primary_port"]))
		r.LinkUp = firstNonEmpty(fields["master_link_status"], fields["primary_link_status"]) == "up"
		r.Offset = atoi64OrZero(firstNonEmpty(fields["slave_repl_offset"], fields["replica_repl_offset"]))
	case RoleUnknown:
		// Nothing to read: the member did not report a role we understand.
	}

	r.Keys = keyspaceTotal(fields)

	return r
}

// keyspaceTotal sums the key counts of the keyspace section, whose lines read
// "db0:keys=3,expires=0,avg_ttl=0". A database with no keys has no line at all, so an empty
// instance sums to zero.
func keyspaceTotal(fields map[string]string) int64 {
	var total int64
	for key, value := range fields {
		if !strings.HasPrefix(key, "db") {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(key, "db")); err != nil {
			// Some other field that happens to start with db, for example db_num.
			continue
		}
		for _, part := range strings.Split(value, ",") {
			name, count, found := strings.Cut(part, "=")
			if !found || strings.TrimSpace(name) != "keys" {
				continue
			}
			total += atoi64OrZero(strings.TrimSpace(count))
		}
	}
	return total
}

// ClusterState is the CLUSTER INFO summary.
//
// The counters are int32 rather than int because that is what the status fields they feed are, and
// every one of them is bounded well below the limit: at most 16384 slots and one node per slot.
// Parsing straight into the final width means no conversion has to be justified later.
type ClusterState struct {
	// OK is cluster_state:ok. Anything else means part of the keyspace is not served.
	OK bool
	// SlotsAssigned is how many of the 16384 slots are covered.
	SlotsAssigned int32
	// KnownNodes is every node in the cluster, primaries and replicas.
	KnownNodes int32
	// Size is the number of primaries serving at least one slot.
	Size int32
}

// TotalSlots is the fixed number of hash slots a Valkey cluster divides its keyspace into.
const TotalSlots = 16384

// Complete reports whether every slot is served, which is the gate an upgrade or a reshard waits
// on.
func (c ClusterState) Complete() bool {
	return c.OK && c.SlotsAssigned == TotalSlots
}

// ParseClusterInfo reads a CLUSTER INFO reply.
func ParseClusterInfo(raw string) ClusterState {
	fields := ParseInfo(raw)
	return ClusterState{
		OK:            fields["cluster_state"] == "ok",
		SlotsAssigned: atoi32OrZero(fields["cluster_slots_assigned"]),
		KnownNodes:    atoi32OrZero(fields["cluster_known_nodes"]),
		Size:          atoi32OrZero(fields["cluster_size"]),
	}
}

// Node is one entry of a CLUSTER NODES reply.
type Node struct {
	// ID is the node's cluster id.
	ID string
	// Host and Port are its client address.
	Host string
	Port int
	// Role is primary or replica.
	Role Role
	// PrimaryID is set on a replica and names the primary it follows.
	PrimaryID string
	// Myself marks the node the reply was requested from.
	Myself bool
	// Failing is true when the node is marked fail or fail?.
	Failing bool
	// Failed is true only for the fail flag. The CLUSTER NODES documentation separates it from
	// fail?, which is one node's suspicion that a majority has not confirmed.
	Failed bool
	// Handshake is true while the node is still being introduced. Such an entry carries a
	// random id rather than the node's own, so it can only be recognised by its address, and a
	// second CLUSTER MEET while it is in this state restarts the introduction instead of
	// finishing it.
	Handshake bool
	// LinkUp is the cluster bus link state.
	LinkUp bool
	// Slots are the slot ranges this node serves, as reported.
	Slots []SlotRange
	// Migrating is true when at least one slot is importing or migrating, which means a reshard
	// is in flight and a second one must not start.
	Migrating bool
	// Open lists those slots with the node on the other side. The CLUSTER NODES documentation
	// puts them on the myself line only, so only the entry of the node that was asked has any.
	Open []OpenSlot
}

// OpenSlot is a slot that is importing to or migrating from the node whose line carries it.
type OpenSlot struct {
	Slot int
	// Peer is the id of the node on the other side: the source of an import, the target of a
	// migration.
	Peer string
	// Importing is true when the slot is arriving at this node, false when it is leaving.
	Importing bool
}

// SlotRange is an inclusive range of hash slots.
type SlotRange struct {
	From int
	To   int
}

// Count is how many slots the range covers.
func (s SlotRange) Count() int { return s.To - s.From + 1 }

// ParseClusterNodes reads a CLUSTER NODES reply. The format is one node per line:
//
//	<id> <ip:port@cport[,hostname]> <flags> <primary> <ping> <pong> <epoch> <link> <slot>...
//
// A malformed line is an error rather than a skipped node: silently dropping one would make the
// operator believe slots are unassigned and start moving data.
func ParseClusterNodes(raw string) ([]Node, error) {
	var nodes []Node

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}

		parts := strings.Fields(line)
		if len(parts) < 8 {
			return nil, fmt.Errorf("parse cluster nodes: line %q has %d fields, want at least 8", line, len(parts))
		}

		node := Node{ID: parts[0]}

		host, port, err := splitNodeAddress(parts[1])
		if err != nil {
			return nil, fmt.Errorf("parse cluster nodes: %w", err)
		}
		node.Host, node.Port = host, port

		for _, flag := range strings.Split(parts[2], ",") {
			switch flag {
			case "myself":
				node.Myself = true
			case "master", "primary":
				node.Role = RolePrimary
			case "slave", "replica":
				node.Role = RoleReplica
			case "fail":
				node.Failing, node.Failed = true, true
			case "fail?":
				node.Failing = true
			case "handshake":
				node.Handshake = true
			}
		}
		if node.Role == "" {
			node.Role = RoleUnknown
		}

		if parts[3] != "-" {
			node.PrimaryID = parts[3]
		}

		node.LinkUp = parts[7] == "connected"

		for _, field := range parts[8:] {
			// An importing or migrating marker is [slot-<-nodeid] or [slot->-nodeid], see the
			// CLUSTER NODES documentation.
			if strings.HasPrefix(field, "[") {
				open, err := parseOpenSlot(field)
				if err != nil {
					return nil, fmt.Errorf("parse cluster nodes: %w", err)
				}
				node.Migrating = true
				node.Open = append(node.Open, open)
				continue
			}
			slots, err := parseSlotRange(field)
			if err != nil {
				return nil, fmt.Errorf("parse cluster nodes: %w", err)
			}
			node.Slots = append(node.Slots, slots)
		}

		nodes = append(nodes, node)
	}

	return nodes, nil
}

// AssignedSlots counts the slots the given nodes serve between them.
func AssignedSlots(nodes []Node) int {
	total := 0
	for _, node := range nodes {
		for _, slots := range node.Slots {
			total += slots.Count()
		}
	}
	return total
}

// Primaries returns the nodes serving as primary.
func Primaries(nodes []Node) []Node {
	var out []Node
	for _, node := range nodes {
		if node.Role == RolePrimary {
			out = append(out, node)
		}
	}
	return out
}

// ReshardInFlight reports whether any node has a slot importing or migrating.
func ReshardInFlight(nodes []Node) bool {
	for _, node := range nodes {
		if node.Migrating {
			return true
		}
	}
	return false
}

func splitNodeAddress(field string) (host string, port int, err error) {
	// Drop the hostname that Valkey appends after a comma, then the cluster bus port after the @.
	addr, _, _ := strings.Cut(field, ",")
	addr, _, _ = strings.Cut(addr, "@")

	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return "", 0, fmt.Errorf("node address %q has no port", field)
	}

	host = addr[:idx]
	port, err = strconv.Atoi(addr[idx+1:])
	if err != nil {
		return "", 0, fmt.Errorf("node address %q: %w", field, err)
	}
	return host, port, nil
}

func parseOpenSlot(field string) (OpenSlot, error) {
	inner := strings.TrimSuffix(strings.TrimPrefix(field, "["), "]")

	slot, peer, importing := "", "", false
	if before, after, ok := strings.Cut(inner, "->-"); ok {
		slot, peer = before, after
	} else if before, after, ok := strings.Cut(inner, "-<-"); ok {
		slot, peer, importing = before, after, true
	} else {
		return OpenSlot{}, fmt.Errorf("open slot %q is neither importing nor migrating", field)
	}

	number, err := strconv.Atoi(slot)
	if err != nil || peer == "" {
		return OpenSlot{}, fmt.Errorf("open slot %q is malformed", field)
	}
	return OpenSlot{Slot: number, Peer: peer, Importing: importing}, nil
}

func parseSlotRange(field string) (SlotRange, error) {
	from, to, found := strings.Cut(field, "-")
	start, err := strconv.Atoi(from)
	if err != nil {
		return SlotRange{}, fmt.Errorf("slot %q: %w", field, err)
	}
	if !found {
		return SlotRange{From: start, To: start}, nil
	}
	end, err := strconv.Atoi(to)
	if err != nil {
		return SlotRange{}, fmt.Errorf("slot %q: %w", field, err)
	}
	if end < start {
		return SlotRange{}, fmt.Errorf("slot range %q ends before it starts", field)
	}
	return SlotRange{From: start, To: end}, nil
}

func atoiOrZero(s string) int {
	value, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return value
}

func atoi32OrZero(s string) int32 {
	value, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	if err != nil {
		return 0
	}
	return int32(value)
}

func atoi64OrZero(s string) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
