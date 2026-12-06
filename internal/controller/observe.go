// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// observeOptions address the members of one StatefulSet.
type observeOptions struct {
	Namespace       string
	StatefulSetName string
	HeadlessService string
	Replicas        int32
	Port            int
	Password        string
	TLS             *tls.Config
}

// String keeps the password out of %v and %s, and so out of a log line that formats the value.
func (o observeOptions) String() string {
	// A type without the methods, so formatting it does not call String again.
	type plain observeOptions
	shown := plain(o)
	shown.Password = secretValue(o.Password)
	return fmt.Sprintf("observeOptions%+v", shown)
}

// GoString keeps the password out of %#v.
func (o observeOptions) GoString() string { return o.String() }

// LogValue keeps the password out of a structured log record.
func (o observeOptions) LogValue() slog.Value { return slog.StringValue(o.String()) }

// observation is what the members reported, plus what that means.
type observation struct {
	// Members is one entry per pod the operator could reach, in ordinal order.
	Members []valkeyv1alpha1.MemberStatus
	// Primary is the pod reporting the primary role. Empty when none does, which is the state a
	// standalone instance has to be brought out of.
	Primary string
	// Primaries counts them. More than one means the members disagree, and writing to either
	// would diverge the data.
	Primaries []string
	// InSyncReplicas are replicas whose link to the primary is up. A replica with the link down
	// serves stale data and does not count.
	InSyncReplicas int32
	// Unreachable names the pods that did not answer.
	Unreachable []string
	// Offsets is the replication offset per pod, used to pick the member with the least data
	// loss when a primary has to be elected.
	Offsets map[string]int64
	// Keys is how many keys each pod holds and Attached how many replicas each has. Together
	// they are what separates a set that has not been formed yet from one that disagrees.
	Keys     map[string]int64
	Attached map[string]int
	// FollowedBy maps a pod to the members that name it as their primary. Read from the
	// replicas rather than from the primary, because a replica that is still syncing is not
	// counted among the primary's connected ones yet and would make a formed instance look
	// like nobody is in charge.
	FollowedBy map[string][]string
}

// Reachable is how many members answered.
func (o observation) Reachable() int { return len(o.Members) }

// Split reports whether the members disagree about who is primary. Promoting or writing in this
// state would diverge the data, so a reconciler stops instead.
func (o observation) Split() bool { return len(o.Primaries) > 1 }

// Unattached are the members that claim the primary role while holding nothing and serving no
// replica.
//
// Nothing in a Valkey configuration file makes a process a replica of another, so this is what
// every member of a new set looks like, and also what a member that joins a formed instance looks
// like: a new pod, or one that restarted onto an empty data directory. Pointing such a member at a
// primary cannot lose anything, because there is nothing on it to lose.
func (o observation) Unattached() []string {
	var out []string
	for _, member := range o.Members {
		if valkey.NormaliseRole(member.Role) != valkey.RolePrimary {
			continue
		}
		if o.Keys[member.Name] == 0 && o.Attached[member.Name] == 0 && len(o.FollowedBy[member.Name]) == 0 {
			out = append(out, member.Name)
		}
	}
	return out
}

// Unformed reports whether the members have never been joined into one instance: every one of them
// is an unattached primary, so there is nothing to preserve and one of them can simply be made the
// primary.
//
// Every member has to have answered. One that did not, for example because it is still loading its
// dataset, may hold data, so the others being empty proves nothing.
func (o observation) Unformed() bool {
	return len(o.Unreachable) == 0 && len(o.Members) > 1 && len(o.Unattached()) == len(o.Members)
}

// AdoptionTarget is the member an unattached primary should be pointed at, empty when the instance
// has no single established primary to offer.
//
// Established means holding data or serving a replica: the role the rest of the instance is built
// on. Two of those is a real disagreement, where picking one would discard the writes the other
// took, and that is not the operator's call to make.
func (o observation) AdoptionTarget() string {
	unattached := make(map[string]struct{}, len(o.Primaries))
	for _, name := range o.Unattached() {
		unattached[name] = struct{}{}
	}

	target := ""
	for _, name := range o.Primaries {
		if _, ok := unattached[name]; ok {
			continue
		}
		if target != "" {
			return ""
		}
		target = name
	}
	return target
}

// observeMembers asks every member what it is.
//
// The members are the source of truth. The operator never infers a role from a pod name or from
// its own status: a failover may have moved the primary without the operator being involved, and
// acting on a stale assumption is how two primaries happen.
func observeMembers(ctx context.Context, dial dialer, opts observeOptions) observation {
	dial = dialerOrDefault(dial)

	port := opts.Port
	if port == 0 {
		port = valkey.PortClient
	}

	out := observation{
		Offsets:    make(map[string]int64, opts.Replicas),
		Keys:       make(map[string]int64, opts.Replicas),
		Attached:   make(map[string]int, opts.Replicas),
		FollowedBy: make(map[string][]string, opts.Replicas),
	}

	// Pod by the address it answers on, so a primary a replica names can be resolved back to the
	// member it is.
	pods := make(map[string]string, opts.Replicas)
	follows := make(map[string]string, opts.Replicas)

	for ordinal := int32(0); ordinal < opts.Replicas; ordinal++ {
		pod := valkey.PodName(opts.StatefulSetName, ordinal)
		host := valkey.PodFQDN(pod, opts.HeadlessService, opts.Namespace)
		pods[host] = pod

		conn, err := dial(dialOptions{
			Host:     host,
			Port:     port,
			Password: opts.Password,
			TLS:      opts.TLS,
		})
		if err != nil {
			out.Unreachable = append(out.Unreachable, pod)
			continue
		}

		state, err := conn.Replication(ctx)
		conn.Close()
		if err != nil {
			out.Unreachable = append(out.Unreachable, pod)
			continue
		}

		member := valkeyv1alpha1.MemberStatus{
			Name:    pod,
			Role:    string(state.Role),
			Version: state.Version,
			Ready:   state.LinkUp,
		}
		out.Members = append(out.Members, member)
		out.Offsets[pod] = state.Offset
		out.Keys[pod] = state.Keys
		out.Attached[pod] = state.ConnectedReplicas

		switch state.Role {
		case valkey.RolePrimary:
			out.Primaries = append(out.Primaries, pod)
		case valkey.RoleReplica:
			follows[pod] = state.PrimaryHost
			if state.LinkUp {
				out.InSyncReplicas++
			}
		case valkey.RoleUnknown:
			// Counted as reachable but neither a primary nor a usable replica.
		}
	}

	// Resolved after the loop, because a replica can name a member that had not been asked yet.
	for replica, primaryHost := range follows {
		if primary, ok := pods[primaryHost]; ok {
			out.FollowedBy[primary] = append(out.FollowedBy[primary], replica)
		}
	}

	if len(out.Primaries) == 1 {
		out.Primary = out.Primaries[0]
	}

	return out
}

// electPrimary picks the member to promote when none is primary.
//
// The highest replication offset wins, because that member holds the most of what the old primary
// acknowledged, so promoting it loses the least. A tie falls back to the lowest ordinal, which
// keeps the choice deterministic rather than dependent on map order.
func electPrimary(o observation) string {
	candidates := make([]valkeyv1alpha1.MemberStatus, 0, len(o.Members))
	for _, member := range o.Members {
		if valkey.NormaliseRole(member.Role) == valkey.RoleReplica {
			candidates = append(candidates, member)
		}
	}
	if len(candidates) == 0 {
		return ""
	}

	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if o.Offsets[left.Name] != o.Offsets[right.Name] {
			return o.Offsets[left.Name] > o.Offsets[right.Name]
		}
		return lowerOrdinal(left.Name, right.Name)
	})

	return candidates[0].Name
}

// lowerOrdinal orders two pods of one StatefulSet by their ordinal, falling back to the name where
// one of them does not carry one.
func lowerOrdinal(left, right string) bool {
	leftOrdinal, leftOK := valkey.PodOrdinal(left)
	rightOrdinal, rightOK := valkey.PodOrdinal(right)
	if leftOK && rightOK {
		return leftOrdinal < rightOrdinal
	}
	return left < right
}

// electBootstrapPrimary picks the primary of a set that was never formed.
//
// The lowest ordinal wins. There is nothing to weigh: every member is empty, so no choice loses
// more data than another, and pod zero is where anyone looking at the instance expects to find the
// primary. Deliberately not electPrimary, which ranks replicas by how much of an acknowledged
// write stream they hold and has no candidates at all before replication exists.
func electBootstrapPrimary(o observation) string {
	best := ""
	for _, member := range o.Members {
		if best == "" || lowerOrdinal(member.Name, best) {
			best = member.Name
		}
	}
	return best
}

// labelPodRoles records on each pod the role its member reported.
//
// The client Service selects on this label, so the label is what moves traffic after a failover.
// It is written from the observation and never from an assumption, which means the Service follows
// reality rather than the operator's intent.
func labelPodRoles(ctx context.Context, c client.Client, namespace string, o observation) error {
	// A member that does not answer is not in o.Members, so its label would otherwise survive
	// the pass that promoted another member. Which role it has is unknown, so it keeps none of
	// primary: the Service must not select it once it is Ready again.
	if err := clearPrimaryLabels(ctx, c, namespace, o.Unreachable); err != nil {
		return err
	}

	for _, member := range o.Members {
		var pod corev1.Pod
		key := client.ObjectKey{Namespace: namespace, Name: member.Name}
		if err := c.Get(ctx, key, &pod); err != nil {
			if apierrors.IsNotFound(err) {
				// The pod went away between the observation and now. The next pass sees the
				// new one.
				continue
			}
			return fmt.Errorf("get pod %s: %w", key, err)
		}

		role := valkey.NormaliseRole(member.Role)
		if pod.Labels[valkey.LabelRole] == string(role) {
			// Unchanged, so no write. A patch on every pass would churn the pod's
			// resourceVersion and wake every watcher for nothing.
			continue
		}

		patched := pod.DeepCopy()
		patched.Labels = valkey.PodRoleLabels(role, pod.Labels)
		if err := c.Patch(ctx, patched, client.MergeFrom(&pod)); err != nil {
			return fmt.Errorf("label pod %s: %w", key, err)
		}
	}

	return nil
}

// clearSplitPrimaryLabels removes the primary role label from every pod while the members disagree
// about who is primary, the unreachable ones included. keep is the one pod that may retain it, and
// empty when no member is confirmed.
//
// A pod still labelled from an earlier pass would receive writes through the client Service that
// the other primary never sees. Other labels stay, and nothing is chosen here: a split is
// reported, not reconciled.
func clearSplitPrimaryLabels(
	ctx context.Context, c client.Client, namespace string, o observation, keep string,
) error {
	names := make([]string, 0, len(o.Members)+len(o.Unreachable))
	for _, member := range o.Members {
		if member.Name != keep {
			names = append(names, member.Name)
		}
	}
	for _, name := range o.Unreachable {
		if name != keep {
			names = append(names, name)
		}
	}

	return clearPrimaryLabels(ctx, c, namespace, names)
}

// clearPrimaryLabels removes the primary role label from the named pods that carry it. Other
// labels, including a replica role, stay as they are.
func clearPrimaryLabels(ctx context.Context, c client.Client, namespace string, names []string) error {
	for _, name := range names {
		var pod corev1.Pod
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := c.Get(ctx, key, &pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get pod %s: %w", key, err)
		}

		if pod.Labels[valkey.LabelRole] != string(valkey.RolePrimary) {
			continue
		}

		patched := pod.DeepCopy()
		delete(patched.Labels, valkey.LabelRole)
		if err := c.Patch(ctx, patched, client.MergeFrom(&pod)); err != nil {
			return fmt.Errorf("unlabel pod %s: %w", key, err)
		}
	}

	return nil
}
