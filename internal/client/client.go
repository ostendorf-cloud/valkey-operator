// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	valkeygo "github.com/valkey-io/valkey-go"

	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// Options describe one member to talk to.
type Options struct {
	// Host and Port of the member. The host is its fully qualified pod DNS name.
	Host string
	Port int

	// Username and Password authenticate the connection. Empty means no authentication.
	Username string
	Password string

	// TLS is set when the member serves TLS. The operator is a client here, so this carries the
	// CA it verifies against and, with mutual TLS, its own certificate.
	TLS *tls.Config

	// Timeout bounds a single command. Every call also respects its context; this is the floor
	// so a hung member cannot hold a reconcile open indefinitely.
	Timeout time.Duration
}

// String keeps the password out of %v and %s, and so out of a log line that formats the value.
func (o Options) String() string {
	// A type without the methods, so formatting it does not call String again.
	type plain Options
	shown := plain(o)
	shown.Password = valkey.RedactPassword(o.Password)
	return fmt.Sprintf("Options%+v", shown)
}

// GoString keeps the password out of %#v.
func (o Options) GoString() string { return o.String() }

// LogValue keeps the password out of a structured log record.
func (o Options) LogValue() slog.Value { return slog.StringValue(o.String()) }

const defaultTimeout = 5 * time.Second

// Client talks to exactly one Valkey member.
//
// Cluster topology discovery is deliberately off. An admin command has to reach the node it was
// addressed to: CLUSTER NODES answered by a different node describes a different point of view,
// and a redirected CLUSTER SETSLOT would assign a slot on the wrong member.
type Client struct {
	conn    valkeygo.Client
	address string
	timeout time.Duration

	// username and password are kept to authenticate the destination of a MIGRATE. They never
	// appear in an error or a log line. String and GoString keep them out of formatted output.
	username string
	password string
}

// New connects to a member. A member that is down returns an error here, which a reconciler reads
// as unreachable rather than as a failure of its own.
func New(opts Options) (*Client, error) {
	if opts.Host == "" {
		return nil, fmt.Errorf("connect: host is empty")
	}
	port := opts.Port
	if port == 0 {
		port = valkey.PortClient
	}
	address := net.JoinHostPort(opts.Host, strconv.Itoa(port))

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	conn, err := valkeygo.NewClient(valkeygo.ClientOption{
		InitAddress: []string{address},
		Username:    opts.Username,
		Password:    opts.Password,
		TLSConfig:   verifyingTLS(opts.Host, opts.TLS),
		ClientName:  "valkey-operator",
		// The connect needs a deadline of its own: the command timeout below only applies once
		// a connection exists. A reconciler runs one pass at a time, so a dial that never
		// finishes does not fail a pass, it stops every later one from ever starting.
		Dialer: net.Dialer{Timeout: timeout, KeepAlive: timeout},
		// One node, no topology discovery and no redirects. See the type comment.
		ForceSingleClient: true,
		// Client side caching buys nothing here and would hold keyspace data the operator has
		// no business keeping.
		DisableCache:     true,
		ConnWriteTimeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", address, err)
	}

	return &Client{
		conn:     conn,
		address:  address,
		timeout:  timeout,
		username: opts.Username,
		password: opts.Password,
	}, nil
}

// verifyingTLS returns the config the connection dials with: a copy of conf that names the server
// it expects and refuses anything older than TLS 1.2. The caller's config stays untouched, and nil
// stays nil because a plain member needs none.
//
// The server name is set here rather than left to the TLS library, which derives it from the dial
// address only while the field is empty. Stating it keeps the certificate check pinned to the host
// the reconciler addressed, and a test can read it. Verification itself is never switched off: the
// copy always has InsecureSkipVerify cleared, whatever the caller set, and a test pins that a
// config built here rejects a server certificate the given CA did not sign.
func verifyingTLS(host string, conf *tls.Config) *tls.Config {
	if conf == nil {
		return nil
	}
	out := conf.Clone()
	out.InsecureSkipVerify = false
	if out.ServerName == "" {
		out.ServerName = host
	}
	if out.MinVersion < tls.VersionTLS12 {
		out.MinVersion = tls.VersionTLS12
	}
	return out
}

// Address is the member this client talks to, for log and status messages.
func (c *Client) Address() string { return c.address }

// String names the member and nothing else. Without it, formatting a Client with %v or %+v prints
// every field, including the password. The receiver is a value so that a Client that was copied
// is covered as well as a pointer to one.
func (c Client) String() string { return "client(" + c.address + ")" }

// GoString is what %#v prints. It is the same text as String, for the same reason.
func (c Client) GoString() string { return c.String() }

// Close releases the connection.
func (c *Client) Close() {
	if c.conn != nil {
		c.conn.Close()
	}
}

// do runs one command and returns its reply as text.
func (c *Client) do(ctx context.Context, tokens []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	out, err := c.conn.Do(ctx, c.build(tokens)).ToString()
	if err != nil {
		return "", c.failure(tokens, err)
	}
	return stripVerbatimFormat(out), nil
}

// failure turns the error of a command into the error that leaves the client.
//
// A server refusal can quote the argument it refused word for word, and for a command that carries
// a credential that argument is the credential. Such a refusal is reduced to the error code the
// server sent, and the server text is kept out of the returned error. The caller still learns which
// command was refused and by whom. Every other error keeps its cause.
func (c *Client) failure(tokens []string, err error) error {
	if reply, ok := valkeygo.IsValkeyErr(err); ok && carriesCredentials(tokens) {
		return fmt.Errorf("%s on %s: refused by the server with %s, text withheld", tokens[0], c.address, errorCode(reply.Error()))
	}
	return fmt.Errorf("%s on %s: %w", tokens[0], c.address, err)
}

// errorCode returns the leading code word of a server error, such as ERR or WRONGPASS. A message
// that does not start with one is reported as the generic ERR.
func errorCode(message string) string {
	code, _, _ := strings.Cut(message, " ")
	if code == "" || strings.ToUpper(code) != code {
		return "ERR"
	}
	return code
}

// carriesCredentials reports whether a command can hold a password, a password hash or an ACL
// rule among its arguments, so a server reply to it may quote one.
func carriesCredentials(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	switch strings.ToUpper(tokens[0]) {
	case "AUTH", "HELLO", "MIGRATE":
		return true
	case "ACL":
		return len(tokens) > 1 && strings.EqualFold(tokens[1], "SETUSER")
	case "CONFIG":
		return len(tokens) > 2 && strings.EqualFold(tokens[1], "SET") &&
			(strings.EqualFold(tokens[2], "requirepass") || strings.EqualFold(tokens[2], "masterauth"))
	}
	return false
}

// stripVerbatimFormat removes the format marker a RESP3 verbatim string carries.
//
// INFO, CLUSTER INFO and CLUSTER NODES are answered with addReplyVerbatim(…, "txt"), and over
// RESP3 that puts the three byte format and a colon in front of the payload. The client library
// reads a verbatim string the same way it reads a blob and hands the marker through, so the first
// line of the reply arrives glued to it: cluster_state turns into a field called txt and the first
// node of CLUSTER NODES grows a prefixed id. Both are invisible in every later line, which is what
// makes it worth removing here, at the protocol, rather than in each parser.
func stripVerbatimFormat(reply string) string {
	if len(reply) < verbatimMarkerLen || reply[verbatimMarkerLen-1] != ':' {
		return reply
	}
	for i := range verbatimMarkerLen - 1 {
		if reply[i] < 'a' || reply[i] > 'z' {
			return reply
		}
	}
	return reply[verbatimMarkerLen:]
}

// verbatimMarkerLen is the length of a RESP3 verbatim format marker: three bytes and the colon
// that ends them, as in "txt:".
const verbatimMarkerLen = 4

// exec runs one command and discards a reply that carries no information beyond success.
func (c *Client) exec(ctx context.Context, tokens []string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	if err := c.conn.Do(ctx, c.build(tokens)).Error(); err != nil {
		return c.failure(tokens, err)
	}
	return nil
}

func (c *Client) build(tokens []string) valkeygo.Completed {
	return c.conn.B().Arbitrary(tokens[0]).Args(tokens[1:]...).Build()
}

// Ping reports whether the member answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.exec(ctx, cmdPing())
}

// Replication reads the role, the link state and the version the member actually runs.
func (c *Client) Replication(ctx context.Context) (valkey.Replication, error) {
	// Three sections in one reply: the role and the link come from replication, the version from
	// server, and the key counts from keyspace. The key counts are what tell a set that was
	// never formed apart from one whose members disagree about the primary.
	raw, err := c.do(ctx, cmdInfo("replication", "server", "keyspace"))
	if err != nil {
		return valkey.Replication{}, err
	}

	return valkey.ParseReplication(raw), nil
}

// ClusterState reads the CLUSTER INFO summary.
func (c *Client) ClusterState(ctx context.Context) (valkey.ClusterState, error) {
	raw, err := c.do(ctx, cmdClusterInfo())
	if err != nil {
		return valkey.ClusterState{}, err
	}
	return valkey.ParseClusterInfo(raw), nil
}

// ClusterNodes reads the cluster topology as this node sees it.
func (c *Client) ClusterNodes(ctx context.Context) ([]valkey.Node, error) {
	raw, err := c.do(ctx, cmdClusterNodes())
	if err != nil {
		return nil, err
	}
	nodes, err := valkey.ParseClusterNodes(raw)
	if err != nil {
		return nil, fmt.Errorf("from %s: %w", c.address, err)
	}
	return nodes, nil
}

// ClusterMyID is this node's cluster id.
func (c *Client) ClusterMyID(ctx context.Context) (string, error) {
	return c.do(ctx, cmdClusterMyID())
}

// Promote makes the member a primary.
func (c *Client) Promote(ctx context.Context) error {
	return c.exec(ctx, cmdReplicaOfNoOne())
}

// FollowPrimary points the member at a primary.
func (c *Client) FollowPrimary(ctx context.Context, host string, port int) error {
	return c.exec(ctx, cmdReplicaOf(host, port))
}

// Failover asks the primary to hand over to a replica that has caught up. This is the coordinated
// path, so it is the one an upgrade uses before restarting a primary.
func (c *Client) Failover(ctx context.Context) error {
	return c.exec(ctx, cmdFailover())
}

// ClusterMeet introduces another node.
func (c *Client) ClusterMeet(ctx context.Context, host string, port int) error {
	return c.exec(ctx, cmdClusterMeet(host, port))
}

// ClusterReplicate makes this node a replica of a primary.
func (c *Client) ClusterReplicate(ctx context.Context, primaryID string) error {
	return c.exec(ctx, cmdClusterReplicate(primaryID))
}

// ClusterFailover asks a replica to take over its primary, coordinated with the primary.
func (c *Client) ClusterFailover(ctx context.Context) error {
	return c.exec(ctx, cmdClusterFailover())
}

// ClusterForget drops a node from this node's table.
func (c *Client) ClusterForget(ctx context.Context, nodeID string) error {
	return c.exec(ctx, cmdClusterForget(nodeID))
}

// ClusterAddSlots claims an inclusive slot range.
func (c *Client) ClusterAddSlots(ctx context.Context, slots valkey.SlotRange) error {
	return c.exec(ctx, cmdClusterAddSlotsRange(slots.From, slots.To))
}

// ClusterSetSlotNode assigns a slot to a node, the last step of a migration.
func (c *Client) ClusterSetSlotNode(ctx context.Context, slot int, nodeID string) error {
	return c.exec(ctx, cmdClusterSetSlotNode(slot, nodeID))
}

// ClusterSetSlotMigrating marks a slot as leaving, on the source node.
func (c *Client) ClusterSetSlotMigrating(ctx context.Context, slot int, destinationID string) error {
	return c.exec(ctx, cmdClusterSetSlotMigrating(slot, destinationID))
}

// ClusterSetSlotImporting marks a slot as arriving, on the destination node.
func (c *Client) ClusterSetSlotImporting(ctx context.Context, slot int, sourceID string) error {
	return c.exec(ctx, cmdClusterSetSlotImporting(slot, sourceID))
}

// ClusterSetSlotStable clears an importing or migrating mark, rolling a half finished migration
// back.
func (c *Client) ClusterSetSlotStable(ctx context.Context, slot int) error {
	return c.exec(ctx, cmdClusterSetSlotStable(slot))
}

// KeysInSlot returns up to count keys of a slot.
func (c *Client) KeysInSlot(ctx context.Context, slot, count int) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	keys, err := c.conn.Do(ctx, c.build(cmdClusterGetKeysInSlot(slot, count))).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("cluster getkeysinslot on %s: %w", c.address, err)
	}
	return keys, nil
}

// MigrateKeys moves keys to another node. An empty key set is rejected here rather than sent,
// because the KEYS form without a key is a protocol error.
func (c *Client) MigrateKeys(ctx context.Context, host string, port int, keys []string) error {
	if len(keys) == 0 {
		return fmt.Errorf("migrate to %s: no keys given", host)
	}
	// The destination is a member of the same instance, so it takes the credentials this client
	// authenticated with.
	cmd := cmdMigrateKeys(host, port, migrateTimeoutMillis(c.timeout), c.username, c.password, keys)
	return c.exec(ctx, cmd)
}

// migrateTimeoutMillis is the timeout MIGRATE gives its connection to the destination. It is a
// fifth shorter than the deadline of the command, so the server reports a slow destination before
// the client gives up on the whole call and a refusal is not read as a lost connection.
func migrateTimeoutMillis(commandTimeout time.Duration) int {
	return max(int((commandTimeout - commandTimeout/5).Milliseconds()), 1)
}

// SentinelPrimary asks a sentinel which member it currently considers the primary.
//
// This is sentinel's view, not the members'. The operator reads both: the members decide what the
// topology is, and a disagreement with sentinel is worth reporting because it means a failover is
// in progress or sentinel is monitoring something stale.
func (c *Client) SentinelPrimary(ctx context.Context, group string) (valkey.SentinelPrimary, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	reply, err := c.conn.Do(ctx, c.build(cmdSentinelPrimary(group))).AsStrSlice()
	if err != nil {
		return valkey.SentinelPrimary{}, fmt.Errorf("sentinel master on %s: %w", c.address, err)
	}

	primary, err := valkey.ParseSentinelPrimary(reply)
	if err != nil {
		return valkey.SentinelPrimary{}, fmt.Errorf("from %s: %w", c.address, err)
	}
	return primary, nil
}

// SentinelMonitor tells a sentinel which primary to watch.
func (c *Client) SentinelMonitor(ctx context.Context, name, host string, port, quorum int) error {
	return c.exec(ctx, cmdSentinelMonitor(name, host, port, quorum))
}

// SentinelFailover asks sentinel to promote a replica.
func (c *Client) SentinelFailover(ctx context.Context, name string) error {
	return c.exec(ctx, cmdSentinelFailover(name))
}

// ACLSetUser applies a user definition. The rules are upstream ACL syntax.
func (c *Client) ACLSetUser(ctx context.Context, username string, rules []string) error {
	return c.exec(ctx, cmdACLSetUser(username, rules))
}

// ACLDelUser removes a user.
func (c *Client) ACLDelUser(ctx context.Context, username string) error {
	return c.exec(ctx, cmdACLDelUser(username))
}
