// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// Topology names the shape an instance runs in. It is part of the label set, so a selector can
// target one topology without knowing which kind created the pods.
type Topology string

const (
	// TopologyStandalone is one primary with optional read replicas.
	TopologyStandalone Topology = "standalone"
	// TopologySentinel is a primary with replicas and a sentinel quorum.
	TopologySentinel Topology = "sentinel"
	// TopologyCluster is sharded Valkey.
	TopologyCluster Topology = "cluster"
)

// Component distinguishes the pods an instance owns.
type Component string

const (
	// ComponentValkey is a data carrying member.
	ComponentValkey Component = "valkey"
	// ComponentSentinel is a sentinel process.
	ComponentSentinel Component = "sentinel"
	// ComponentBackup is a backup job pod.
	ComponentBackup Component = "backup"
)

// Label keys. The app.kubernetes.io set is the recommended one; the two own keys carry what it
// cannot express.
const (
	LabelName      = "app.kubernetes.io/name"
	LabelInstance  = "app.kubernetes.io/instance"
	LabelComponent = "app.kubernetes.io/component"
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelVersion   = "app.kubernetes.io/version"
	LabelTopology  = "valkey.ostendorf.cloud/topology"
	LabelShard     = "valkey.ostendorf.cloud/shard"
	// LabelRole is maintained on the pods by the reconciler, not by the StatefulSet. The client
	// Service selects on it so writes reach the primary; without it a write would land on
	// whichever member the Service happened to pick.
	LabelRole = "valkey.ostendorf.cloud/role"
	// LabelService distinguishes the Services an instance owns, so a ServiceMonitor can select
	// exactly one of them.
	LabelService = "valkey.ostendorf.cloud/service"

	managedBy = "valkey-operator"
	appName   = "valkey"
)

// ManagedByValue is the value of LabelManagedBy on every object the operator creates. The manager
// selects the Secrets it caches by it.
const ManagedByValue = managedBy

// SelectorLabels are the labels a Service or a StatefulSet selector matches on. They deliberately
// exclude the version, because a selector that changes on every upgrade would orphan the pods it
// was meant to keep.
func SelectorLabels(instance string, topology Topology, component Component) map[string]string {
	return map[string]string{
		LabelName:      appName,
		LabelInstance:  instance,
		LabelComponent: string(component),
		LabelManagedBy: managedBy,
		LabelTopology:  string(topology),
	}
}

// ObjectLabels are the selector labels plus the ones that may change without breaking a selector.
// extra is merged last, so a user supplied label cannot overwrite a selector label.
func ObjectLabels(instance string, topology Topology, component Component, version string, extra map[string]string) map[string]string {
	labels := make(map[string]string, len(extra)+6)
	maps.Copy(labels, extra)
	if version != "" {
		labels[LabelVersion] = version
	}
	maps.Copy(labels, SelectorLabels(instance, topology, component))
	return labels
}

// ShardSelectorLabels target one shard of a cluster.
func ShardSelectorLabels(instance string, shard int32) map[string]string {
	labels := SelectorLabels(instance, TopologyCluster, ComponentValkey)
	labels[LabelShard] = fmt.Sprint(shard)
	return labels
}

// Object names. One function each, so renaming an object is a single edit and no caller builds a
// name by hand.

// MembersName is the StatefulSet carrying the data members of a standalone or sentinel instance.
func MembersName(instance string) string { return instance }

// ShardName is the StatefulSet carrying one shard of a cluster.
func ShardName(instance string, shard int32) string {
	return fmt.Sprintf("%s-shard-%d", instance, shard)
}

// SentinelName is the StatefulSet carrying the sentinel processes.
func SentinelName(instance string) string { return instance + "-sentinel" }

// HeadlessServiceName gives every member a stable DNS name. Replication and the cluster bus
// address members through it, never through the client Service.
func HeadlessServiceName(instance string) string { return instance + "-headless" }

// ClientServiceName is what applications connect to.
func ClientServiceName(instance string) string { return instance }

// SentinelServiceName is what sentinel aware clients query for the current primary.
func SentinelServiceName(instance string) string { return instance + "-sentinel" }

// ConfigSecretName holds the rendered configuration. A Secret rather than a ConfigMap, because
// Valkey has no file based requirepass and the password therefore lands in the file itself.
func ConfigSecretName(instance string) string { return instance + "-config" }

// AuthSecretName holds the generated password when the spec references none.
func AuthSecretName(instance string) string { return instance + "-auth" }

// TLSSecretName holds the certificate cert-manager issues when an issuerRef is given.
func TLSSecretName(instance string) string { return instance + "-tls" }

// DisruptionBudgetName is the budget protecting the members.
func DisruptionBudgetName(instance string) string { return instance }

// BackupScheduleName is the CronJob writing snapshots.
func BackupScheduleName(instance string) string { return instance + "-backup" }

// ShardBackupScheduleName is the CronJob writing one shard's snapshots. A cluster gets one per
// shard, because a single dump holds only the slots of the node it was taken from.
func ShardBackupScheduleName(instance string, shard int32) string {
	return fmt.Sprintf("%s-backup-shard-%d", instance, shard)
}

// AnnotationSnapshot asks for a snapshot now, outside the schedule, which is what anyone does
// before an upgrade or a risky change.
//
// The value names the request rather than describing it: the operator takes one snapshot per
// value, so asking again means setting a new one. A timestamp is the obvious choice.
const AnnotationSnapshot = "valkey.ostendorf.cloud/snapshot"

// SnapshotJobName is the Job one snapshot request runs in. The request is part of the name, so a
// reconcile that happens twice finds the Job it would have created instead of taking a second
// snapshot.
func SnapshotJobName(instance, request string) string {
	return fmt.Sprintf("%s-snapshot-%s", instance, request)
}

// ShardSnapshotJobName is one shard's part of a snapshot request, for the same reason each shard
// has its own schedule.
func ShardSnapshotJobName(instance string, shard int32, request string) string {
	return fmt.Sprintf("%s-snapshot-shard-%d-%s", instance, shard, request)
}

// ValidSnapshotRequest reports whether an annotation value can be part of an object name. The
// value reaches a Job name and from there a pod name, so anything a label value would allow is
// too much: it has to be a DNS label, and short enough to leave room for the instance and the
// suffix Kubernetes adds.
func ValidSnapshotRequest(request string) bool {
	if request == "" || len(request) > MaxSnapshotRequest {
		return false
	}
	return snapshotRequest.MatchString(request)
}

// MaxSnapshotRequest bounds the annotation value, so that the instance name, the longest prefix
// this adds and the suffix a Job appends to its pod still fit in the 63 characters an object name
// has. A timestamp in seconds is ten.
const MaxSnapshotRequest = 16

var snapshotRequest = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// UserSecretName holds a generated ValkeyUser password. It derives from the name of the ValkeyUser
// object and never from spec.username: two ValkeyUsers on different instances may carry the same
// username, and the object name is what is unique within a namespace. Taking the object makes
// the wrong input impossible to pass.
func UserSecretName(user *valkeyv1alpha1.ValkeyUser) string { return user.Name + "-valkey-user" }

// PodFQDN is the in cluster DNS name of one member, which is what replicaof and the sentinel
// monitor directive have to be given. A short name resolves differently depending on the client
// pod's namespace, so the full form is used everywhere.
func PodFQDN(pod, headlessService, namespace string) string {
	return fmt.Sprintf("%s.%s.%s.svc.cluster.local", pod, headlessService, namespace)
}

// PodName is the name a StatefulSet gives its ordinal-th pod.
func PodName(statefulSet string, ordinal int32) string {
	return fmt.Sprintf("%s-%d", statefulSet, ordinal)
}

// PodOrdinal reads the ordinal back off a pod name, reporting false for a name that does not end
// in one.
//
// Ordinals have to be compared as numbers: sorted as text, cache-10 comes before cache-2, which
// would make the operator pick a different member than the one it means to.
func PodOrdinal(pod string) (int32, bool) {
	index := strings.LastIndex(pod, "-")
	if index < 0 || index == len(pod)-1 {
		return 0, false
	}

	ordinal, err := strconv.ParseInt(pod[index+1:], 10, 32)
	if err != nil || ordinal < 0 {
		return 0, false
	}
	return int32(ordinal), true
}
