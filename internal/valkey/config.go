// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Ports the operator assigns. The cluster bus is the client port plus 10000, which is what Valkey
// itself assumes when no bus port is configured.
const (
	PortClient      = 6379
	PortClientTLS   = 6380
	PortSentinel    = 26379
	PortSentinelTLS = 26380
	PortExporter    = 9121

	clusterBusOffset = 10000

	// PortClusterBus is the bus port for the default client port. A constant rather than a call,
	// so every conversion to the int32 a Service port needs is checked at compile time.
	PortClusterBus = PortClient + clusterBusOffset

	// DataDir is where the volume is mounted, persistent or not, so the configuration does not
	// change when persistence is switched on.
	DataDir = "/data"
	// ConfigDir holds the rendered configuration.
	ConfigDir = "/etc/valkey"
	// TLSDir holds the certificate material. A sibling of ConfigDir rather than a directory
	// inside it: nesting one Secret mount inside another shadows the outer one's content at
	// that path, which is a trap nobody needs.
	TLSDir = "/etc/valkey-tls"
	// ConfigFile is the key in the Secret and the file name in ConfigDir.
	ConfigFile = "valkey.conf"

	// RunAsUser and RunAsGroup are the uid and gid the official image creates. The volume is
	// made writable through fsGroup rather than by running as root.
	RunAsUser  int64 = 999
	RunAsGroup int64 = 1000
)

// ClusterBusPort is the port the cluster bus listens on for a given client port.
func ClusterBusPort(clientPort int) int { return clientPort + clusterBusOffset }

// MemberBusPort is the cluster bus port of a member. With tls-cluster on, which the rendered
// configuration sets whenever TLS is on in cluster mode, the bus is derived from the TLS port.
// Checked against src/cluster_legacy.c: defaultClientPort() returns tls_port under tls-cluster and
// clusterInitLast listens on cluster_port when set, else defaultClientPort() + CLUSTER_PORT_INCR.
// The configuration sets no cluster-port, so the bus is 16380 with TLS and 16379 without.
//
// It returns an int32, the type of a container and a Service port, from constants so the
// conversion is checked at compile time.
func MemberBusPort(tls bool) int32 {
	if tls {
		return PortClientTLS + clusterBusOffset
	}
	return PortClusterBus
}

// reservedDirectives are the valkey.conf keys the operator derives from the spec. Letting a user
// override one would mean the rendered configuration no longer matches the Kubernetes objects
// around it, so an override is rejected instead of silently dropped.
var reservedDirectives = []string{
	"aclfile",
	"appendfilename",
	"appendfsync",
	"appendonly",
	"bind",
	"cluster-announce-bus-port",
	"cluster-announce-hostname",
	"cluster-announce-port",
	"cluster-config-file",
	"cluster-enabled",
	"cluster-preferred-endpoint-type",
	"daemonize",
	"dbfilename",
	"dir",
	"logfile",
	"masterauth",
	"masteruser",
	"pidfile",
	"port",
	"primaryauth",
	"primaryuser",
	"protected-mode",
	"replicaof",
	"requirepass",
	"save",
	"slaveof",
	"tls-auth-clients",
	"tls-auth-clients-user",
	"tls-ca-cert-file",
	"tls-cert-file",
	"tls-cluster",
	"tls-key-file",
	"tls-port",
	"tls-replication",
	"unixsocket",
}

// ErrReservedDirective is returned when an override targets a directive the operator owns.
var ErrReservedDirective = errors.New("directive is owned by the operator")

// ValidateOverrides reports every reserved directive in one error rather than the first, so a user
// fixing a spec sees the whole list at once.
func ValidateOverrides(overrides map[string]string) error {
	var bad []string
	for key := range overrides {
		if slices.Contains(reservedDirectives, strings.ToLower(strings.TrimSpace(key))) {
			bad = append(bad, key)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%w: %s", ErrReservedDirective, strings.Join(bad, ", "))
}

// ReservedDirectives returns the directives the operator owns.
func ReservedDirectives() []string { return slices.Clone(reservedDirectives) }

// Settings is everything the operator decides about one member's configuration. It carries no
// Kubernetes types so the renderer stays testable without a cluster.
type Settings struct {
	// Topology the member belongs to.
	Topology Topology

	// Password enables authentication. Valkey has no file based variant of requirepass, so the
	// password is rendered into the configuration itself, which is why the rendered file is
	// stored in a Secret and never in a ConfigMap.
	//
	// There is deliberately no aclfile here: ValkeyUser applies its users to the running members
	// instead. See the comment on ACLRules for why.
	Password string

	// TLS serves the TLS port.
	TLS bool
	// TLSAuthClients closes the plain port and demands a client certificate.
	TLSAuthClients bool

	// AppendOnly and AppendFsync configure the AOF.
	AppendOnly  bool
	AppendFsync string
	// SnapshotRules are RDB save points. Empty renders an explicit "save" with no argument,
	// which is how snapshotting is turned off.
	SnapshotRules []string

	// MaxMemory in bytes, zero to leave it unset. Derived from the container memory limit, so a
	// member evicts keys instead of being OOM killed.
	MaxMemory int64
	// MaxMemoryPolicy applies only when MaxMemory is set.
	MaxMemoryPolicy string

	// Overrides are the user supplied directives, already validated.
	Overrides map[string]string
}

// String keeps the password out of %v and %s. Render reads the field itself and is not affected.
func (s Settings) String() string {
	// A type without the methods, so formatting it does not call String again.
	type plain Settings
	shown := plain(s)
	shown.Password = RedactPassword(s.Password)
	return fmt.Sprintf("Settings%+v", shown)
}

// GoString keeps the password out of %#v.
func (s Settings) GoString() string { return s.String() }

// LogValue keeps the password out of a structured log record.
func (s Settings) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Render produces valkey.conf. The output is deterministic for equal input: the operator writes it
// into a ConfigMap on every reconcile, and a map iteration order would make every pass look like a
// change and restart the members forever.
func Render(s Settings) string {
	var b strings.Builder

	writeHead(&b, s)

	if s.Password != "" {
		writeString(&b, "requirepass", s.Password)
		// primaryauth as well, because a replica authenticates against its primary with the
		// same credential and would otherwise never sync.
		writeString(&b, "primaryauth", s.Password)
	}

	writeTail(&b, s)

	return b.String()
}

// RenderShape produces the same configuration as Render without the authentication directives,
// whatever Settings.Password holds. Its code path never reads the password, so what it returns can
// be compared or fingerprinted without the credential being part of it.
func RenderShape(s Settings) string {
	var b strings.Builder

	writeHead(&b, s)
	writeTail(&b, s)

	return b.String()
}

// writeHead writes the configuration up to the place where the authentication directives go.
func writeHead(b *strings.Builder, s Settings) {
	b.WriteString("# Managed by valkey-operator. Changes are overwritten on the next reconcile.\n")
	b.WriteString("# Add directives through spec.config instead.\n\n")

	// Listening. The plain port is closed only when client certificates are mandatory, so
	// turning on TLS alone does not break existing clients.
	if s.TLS && s.TLSAuthClients {
		b.WriteString("port 0\n")
	} else {
		writeInt(b, "port", PortClient)
	}
	if s.TLS {
		writeInt(b, "tls-port", PortClientTLS)
		writeString(b, "tls-cert-file", TLSDir+"/tls.crt")
		writeString(b, "tls-key-file", TLSDir+"/tls.key")
		writeString(b, "tls-ca-cert-file", TLSDir+"/ca.crt")
		writeString(b, "tls-auth-clients", boolWord(s.TLSAuthClients, "yes", "no"))
		if s.Topology == TopologyCluster {
			writeString(b, "tls-cluster", "yes")
		}
		writeString(b, "tls-replication", "yes")
	}

	// Every interface: a member is reached through its pod IP, and the pod IP is not known when
	// the configuration is rendered. Network policy is the boundary here, not a bind address.
	writeString(b, "bind", "* -::*")
	writeString(b, "protected-mode", "no")

	// Storage. The directory is the same whether or not the volume is persistent.
	writeString(b, "dir", DataDir)
	writeString(b, "dbfilename", "dump.rdb")

	if len(s.SnapshotRules) == 0 {
		b.WriteString("save \"\"\n")
	} else {
		for _, rule := range s.SnapshotRules {
			writeString(b, "save", rule)
		}
	}

	writeString(b, "appendonly", boolWord(s.AppendOnly, "yes", "no"))
	if s.AppendOnly {
		fsync := s.AppendFsync
		if fsync == "" {
			fsync = "everysec"
		}
		writeString(b, "appendfsync", fsync)
	}
}

// writeTail writes the configuration after the place where the authentication directives go.
func writeTail(b *strings.Builder, s Settings) {
	if s.MaxMemory > 0 {
		writeInt64(b, "maxmemory", s.MaxMemory)
		policy := s.MaxMemoryPolicy
		if policy == "" {
			policy = "noeviction"
		}
		writeString(b, "maxmemory-policy", policy)
	}

	if s.Topology == TopologyCluster {
		writeString(b, "cluster-enabled", "yes")
		writeString(b, "cluster-config-file", DataDir+"/nodes.conf")
	}

	// Last, deliberately: Valkey lets a later occurrence of a directive win, so an override of a
	// non reserved directive such as maxmemory takes effect without the renderer having to know
	// which defaults it is allowed to skip.
	if len(s.Overrides) > 0 {
		b.WriteString("\n# spec.config\n")
		keys := make([]string, 0, len(s.Overrides))
		for key := range s.Overrides {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			writeString(b, key, s.Overrides[key])
		}
	}
}

func writeString(b *strings.Builder, key, value string) {
	b.WriteString(key)
	b.WriteByte(' ')
	b.WriteString(value)
	b.WriteByte('\n')
}

func writeInt(b *strings.Builder, key string, value int) {
	writeString(b, key, strconv.Itoa(value))
}

func writeInt64(b *strings.Builder, key string, value int64) {
	writeString(b, key, strconv.FormatInt(value, 10))
}

func boolWord(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}
