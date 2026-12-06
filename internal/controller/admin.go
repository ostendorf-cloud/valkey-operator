// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"

	"github.com/ostendorf-cloud/valkey-operator/internal/client"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// admin is the slice of the Valkey admin protocol the reconcilers use.
//
// Declared here, at the consumer, and deliberately narrow: the reconcilers need to learn a role
// and move a primary, not the whole command set. It also draws the line envtest cannot cross,
// because there are no Valkey processes behind an envtest API server, so the logic that decides
// what to do with what a member reports is tested against a fake instead of a cluster.
type admin interface {
	// Ping reports whether the process answers at all, which is how sentinels are counted
	// without asking them anything topology specific.
	Ping(ctx context.Context) error
	// Replication is the role, the link state and the version the member runs.
	Replication(ctx context.Context) (valkey.Replication, error)
	// Promote makes the member a primary.
	Promote(ctx context.Context) error
	// FollowPrimary points the member at a primary.
	FollowPrimary(ctx context.Context, host string, port int) error
	// Failover hands a primary over to a replica that has caught up.
	Failover(ctx context.Context) error
	// ClusterState and ClusterNodes describe a sharded cluster.
	ClusterState(ctx context.Context) (valkey.ClusterState, error)
	ClusterNodes(ctx context.Context) ([]valkey.Node, error)
	ClusterMyID(ctx context.Context) (string, error)
	// ClusterMeet introduces another node, ClusterAddSlots claims a range and
	// ClusterReplicate attaches this node to a primary. Together they form a cluster.
	ClusterMeet(ctx context.Context, host string, port int) error
	ClusterAddSlots(ctx context.Context, slots valkey.SlotRange) error
	ClusterReplicate(ctx context.Context, primaryID string) error
	// ClusterFailover is run on a replica and hands it its primary's slots. ClusterForget drops
	// a node that is gone from this node's table.
	ClusterFailover(ctx context.Context) error
	ClusterForget(ctx context.Context, nodeID string) error
	// The slot migration commands, in the order a move needs them.
	ClusterSetSlotImporting(ctx context.Context, slot int, sourceID string) error
	ClusterSetSlotMigrating(ctx context.Context, slot int, destinationID string) error
	ClusterSetSlotNode(ctx context.Context, slot int, nodeID string) error
	ClusterSetSlotStable(ctx context.Context, slot int) error
	KeysInSlot(ctx context.Context, slot, count int) ([]string, error)
	MigrateKeys(ctx context.Context, host string, port int, keys []string) error
	// SentinelPrimary is the member a sentinel currently considers primary.
	SentinelPrimary(ctx context.Context, group string) (valkey.SentinelPrimary, error)
	// SentinelMonitor corrects a sentinel that watches the wrong address.
	SentinelMonitor(ctx context.Context, group, host string, port, quorum int) error
	// SentinelFailover asks the sentinels to move the primary. In a sentinel instance this is
	// the only way to move it: a handover the operator performs on the member itself leaves the
	// sentinels monitoring the one they were told about.
	SentinelFailover(ctx context.Context, group string) error
	// ACLSetUser applies a user to a running member and ACLDelUser removes one.
	ACLSetUser(ctx context.Context, username string, rules []string) error
	ACLDelUser(ctx context.Context, username string) error
	// Close releases the connection.
	Close()
}

// dialOptions address one member.
type dialOptions struct {
	Host     string
	Port     int
	Password string
	TLS      *tls.Config
}

// String keeps the password out of %v and %s, and so out of a log line that formats the value.
func (o dialOptions) String() string {
	return fmt.Sprintf("dialOptions{Host:%s Port:%d Password:%s TLS:%t}",
		o.Host, o.Port, secretValue(o.Password), o.TLS != nil)
}

// GoString keeps the password out of %#v.
func (o dialOptions) GoString() string { return o.String() }

// LogValue keeps the password out of a structured log record.
func (o dialOptions) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("host", o.Host),
		slog.Int("port", o.Port),
		slog.String("password", secretValue(o.Password)),
		slog.Bool("tls", o.TLS != nil),
	)
}

// dialer opens an admin connection. A field rather than a direct call, so a test supplies a fake
// and the reconciler logic is exercised without a Valkey process.
type dialer func(dialOptions) (admin, error)

// dialValkey is the real dialer.
func dialValkey(opts dialOptions) (admin, error) {
	return client.New(client.Options{
		Host:     opts.Host,
		Port:     opts.Port,
		Password: opts.Password,
		TLS:      opts.TLS,
	})
}

// dialerOrDefault lets a reconciler leave its dialer unset in production.
func dialerOrDefault(d dialer) dialer {
	if d != nil {
		return d
	}
	return dialValkey
}
