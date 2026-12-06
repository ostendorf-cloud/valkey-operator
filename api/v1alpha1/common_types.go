// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Condition types every kind reports. Ready is the summary condition; the others describe one
// phase each, all in positive polarity.
const (
	// ConditionReady is true once the topology serves traffic at the requested size.
	ConditionReady = "Ready"
	// ConditionConfigured is true once the rendered configuration matches the spec.
	ConditionConfigured = "Configured"
	// ConditionPersistenceReady is true once every requested volume is bound.
	ConditionPersistenceReady = "PersistenceReady"
	// ConditionTLSReady is true once the serving certificate is present and usable.
	ConditionTLSReady = "TLSReady"
	// ConditionBackupReady is true once the backup schedule is installed and the last run
	// succeeded.
	ConditionBackupReady = "BackupReady"
	// ConditionUpgradeComplete is true when no member runs a version other than the requested
	// one.
	ConditionUpgradeComplete = "UpgradeComplete"
)

// Finalizer is set on resources whose cleanup owner references cannot perform, such as removing a
// node from a running cluster before its volume disappears.
const Finalizer = "valkey.ostendorf.cloud/finalizer"

// PersistenceSpec controls whether data outlives a pod restart. Disabled means the data directory
// is an emptyDir and every member starts empty after a reschedule, which is the right choice for
// a pure cache and the wrong one for anything else.
// +kubebuilder:validation:XValidation:rule="!self.enabled || has(self.size)",message="size is required when persistence is enabled"
type PersistenceSpec struct {
	// enabled gives every member a PersistentVolumeClaim instead of an emptyDir.
	// +optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// size is the volume requested per member. Treat it as fixed once the instance has volumes.
	// The operator only renders the volume claim template. It never patches or resizes an existing
	// claim, and Kubernetes does not change a StatefulSet volume claim template in place.
	// +optional
	Size *resource.Quantity `json:"size,omitempty"`

	// storageClassName selects the storage class. Empty uses the cluster default, which is worth
	// setting explicitly for anything that matters.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// accessModes defaults to ReadWriteOnce, which is what a single member needs.
	// +optional
	// +listType=atomic
	AccessModes []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`

	// appendOnly enables the append only file. Durable to the last fsync rather than to the last
	// snapshot, at the cost of write throughput. Defaults to true, and takes effect only while
	// enabled is true: with persistence off the append only file stays off.
	// +optional
	// +kubebuilder:default=true
	AppendOnly bool `json:"appendOnly"`

	// appendFsync is the AOF flush policy.
	// +optional
	// +kubebuilder:default=everysec
	// +kubebuilder:validation:Enum=always;everysec;no
	AppendFsync string `json:"appendFsync,omitempty"`

	// snapshotRules are the RDB save points, in the "<seconds> <changes>" form Valkey expects.
	// There is no default. The empty list disables snapshotting, which is only safe with appendOnly
	// on.
	// +optional
	// +listType=atomic
	SnapshotRules []string `json:"snapshotRules,omitempty"`
}

// AuthSpec controls the password every client has to present. On by default: a Valkey without
// authentication is readable and writable by every pod that can reach its Service.
type AuthSpec struct {
	// enabled turns on requirepass and the matching primary credentials.
	// +optional
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`

	// secretRef names an existing Secret holding the password. Left empty, the operator generates
	// one and reports its name in the status, so nothing is ever deployed unauthenticated by
	// accident. The members restart when the Secret's resourceVersion changes, so any write to it,
	// including one that touches only a label or an annotation, rolls every member one at a time.
	// This holds for the generated Secret too.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`

	// passwordKey is the key inside the Secret.
	// +optional
	// +kubebuilder:default=password
	PasswordKey string `json:"passwordKey,omitempty"`
}

// TLSSpec controls transport encryption. In cluster mode this covers the bus between nodes as
// well, not only client connections.
// +kubebuilder:validation:XValidation:rule="!self.enabled || (has(self.secretRef) != has(self.issuerRef))",message="exactly one of secretRef or issuerRef is required when tls is enabled"
type TLSSpec struct {
	// enabled serves TLS and, unless requireClientCerts says otherwise, still accepts the plain
	// port for clients that cannot do TLS yet.
	// +optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// secretRef names a Secret of type kubernetes.io/tls holding tls.crt, tls.key and ca.crt.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`

	// issuerRef points at a cert-manager Issuer or ClusterIssuer. The operator then owns the
	// Certificate and the renewal, and cert-manager has to be installed.
	// +optional
	IssuerRef *IssuerReference `json:"issuerRef,omitempty"`

	// requireClientCerts closes the plain port and demands mutual TLS. Clients without a
	// certificate stop working the moment this is set.
	// +optional
	// +kubebuilder:default=false
	RequireClientCerts bool `json:"requireClientCerts"`
}

// IssuerReference identifies a cert-manager issuer.
type IssuerReference struct {
	// name of the issuer.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// kind of the issuer.
	// +optional
	// +kubebuilder:default=Issuer
	// +kubebuilder:validation:Enum=Issuer;ClusterIssuer
	Kind string `json:"kind,omitempty"`
}

// MetricsSpec controls the Prometheus exporter.
type MetricsSpec struct {
	// enabled adds an exporter sidecar to every member.
	// +optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// image is the exporter image. Empty runs the operator's default, a pinned redis_exporter
	// release from docker.io/oliver006. Set it for a mirror or a private registry.
	// +optional
	Image string `json:"image,omitempty"`

	// serviceMonitor creates a ServiceMonitor. Requires the Prometheus operator CRDs; without
	// them the operator reports it in the status instead of failing the reconcile.
	// +optional
	// +kubebuilder:default=false
	ServiceMonitor bool `json:"serviceMonitor"`

	// resources for the exporter sidecar.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitzero"`
}

// S3Spec describes where backups are written. Any S3 compatible endpoint works.
type S3Spec struct {
	// bucket the snapshots are written to.
	// +required
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`

	// region of the bucket. Empty leaves AWS_REGION unset in the job, so the aws CLI applies its
	// own region resolution. Set it for AWS S3.
	// +optional
	Region string `json:"region,omitempty"`

	// endpoint for an S3 compatible service. Empty targets AWS S3. A backup requires https://,
	// because a snapshot holds the whole dataset.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// prefix placed in front of every object key, so one bucket can hold several instances.
	// A backup requires one, because retention prunes under it.
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// credentialsSecretRef names a Secret with accessKeyId and secretAccessKey.
	// +required
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`
}

// BackupSpec schedules snapshots to object storage. The operator runs BGSAVE on a replica where
// one exists, so a backup does not stall writes on the primary.
// +kubebuilder:validation:XValidation:rule="!self.enabled || has(self.s3)",message="s3 is required when backups are enabled"
// +kubebuilder:validation:XValidation:rule="!self.enabled || !has(self.s3) || (has(self.s3.prefix) && size(self.s3.prefix) > 0)",message="s3.prefix is required when backups are enabled, retention prunes under it"
// +kubebuilder:validation:XValidation:rule="!has(self.s3) || !has(self.s3.endpoint) || size(self.s3.endpoint) == 0 || self.s3.endpoint.lowerAscii().startsWith('https://')",message="s3.endpoint must use https://, snapshots must not travel in clear"
type BackupSpec struct {
	// enabled installs the backup CronJob.
	// +optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// schedule in cron syntax.
	// +optional
	// +kubebuilder:default="0 2 * * *"
	Schedule string `json:"schedule,omitempty"`

	// retain is how many snapshots are kept. Older ones are deleted after a successful run, never
	// before, so a failing backup cannot prune the last good snapshot. Only timestamped snapshots
	// directly under the schedule's own prefix count and are pruned. Named snapshots, shard
	// sub prefixes and foreign objects are left alone.
	// +optional
	// +kubebuilder:default=7
	// +kubebuilder:validation:Minimum=1
	Retain int32 `json:"retain,omitempty"`

	// s3 is the destination.
	// +optional
	S3 *S3Spec `json:"s3,omitempty"`

	// uploaderImage provides the aws CLI the backup and restore jobs call. Empty runs the
	// operator's default, a pinned amazon/aws-cli release from docker.io. Set this for a mirror
	// or a private registry.
	// +optional
	UploaderImage string `json:"uploaderImage,omitempty"`
}

// RestoreSpec seeds a new resource from a snapshot. It is read once, when the data directory is
// still empty; it never overwrites a populated member.
type RestoreSpec struct {
	// snapshotKey is the object key of the RDB file to restore, relative to the prefix.
	// +required
	// +kubebuilder:validation:MinLength=1
	SnapshotKey string `json:"snapshotKey"`

	// s3 is the source.
	// +required
	S3 S3Spec `json:"s3"`
}

// UpgradeStrategy selects how a version change is rolled out.
// +kubebuilder:validation:Enum=RollingFailover;OnDelete
type UpgradeStrategy string

const (
	// UpgradeRollingFailover restarts replicas first and fails the primary over before touching
	// it, gated on Valkey reporting healthy rather than on pod readiness alone.
	UpgradeRollingFailover UpgradeStrategy = "RollingFailover"
	// UpgradeOnDelete changes nothing until a pod is deleted by hand.
	UpgradeOnDelete UpgradeStrategy = "OnDelete"
)

// AntiAffinityMode selects how strictly members are kept apart.
// +kubebuilder:validation:Enum=Required;Preferred;None
type AntiAffinityMode string

const (
	// AntiAffinityRequired refuses to schedule two members onto the same topology domain. A
	// cluster with fewer domains than members then has pods left pending, which is the honest
	// outcome.
	AntiAffinityRequired AntiAffinityMode = "Required"
	// AntiAffinityPreferred spreads members where possible.
	AntiAffinityPreferred AntiAffinityMode = "Preferred"
	// AntiAffinityNone places no constraint.
	AntiAffinityNone AntiAffinityMode = "None"
)

// PlacementSpec controls scheduling and disruption. The defaults assume that losing a node must
// not take the instance down.
type PlacementSpec struct {
	// antiAffinity keeps members off the same topology domain.
	// +optional
	// +kubebuilder:default=Preferred
	AntiAffinity AntiAffinityMode `json:"antiAffinity,omitempty"`

	// topologyKey is the domain members are spread over. The node name protects against a node
	// loss; a zone label protects against a zone loss.
	// +optional
	// +kubebuilder:default="kubernetes.io/hostname"
	TopologyKey string `json:"topologyKey,omitempty"`

	// podDisruptionBudget keeps a voluntary disruption, such as a drain, from taking quorum
	// below what the topology survives.
	// +optional
	// +kubebuilder:default=true
	PodDisruptionBudget bool `json:"podDisruptionBudget"`

	// nodeSelector restricts members to matching nodes.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations applied to every member.
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// topologySpreadConstraints applied on top of the anti affinity rule, for finer control.
	// +optional
	// +listType=atomic
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
}

// NetworkPolicySpec controls the NetworkPolicy the operator owns for the instance. It restricts
// ingress only. It is not a default deny policy for the namespace.
//
// The policy needs a network plugin that enforces NetworkPolicy. Without one it has no effect.
// +kubebuilder:validation:XValidation:rule="!self.enabled || has(self.operator)",message="operator is required when the network policy is enabled"
type NetworkPolicySpec struct {
	// enabled creates the NetworkPolicy. Once it exists, only the peers named here, the members of
	// the instance and the operator can reach the pods.
	// +optional
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// clients are the peers allowed to reach the client port and, in sentinel mode, the sentinel
	// port. An empty list lets no application in.
	// +optional
	// +listType=atomic
	Clients []networkingv1.NetworkPolicyPeer `json:"clients,omitempty"`

	// operator selects the operator pods, which need the client port and the sentinel port to
	// manage the instance. Required while the policy is enabled, because a default selector would
	// have to match by label alone and so admit any pod with that label. Give a namespaceSelector
	// together with a podSelector, so only the operator's own pods match.
	// +optional
	Operator *networkingv1.NetworkPolicyPeer `json:"operator,omitempty"`

	// monitoringNamespaceSelector selects the namespaces that may scrape the exporter port. Empty
	// lets nothing scrape it. It only matters while metrics are enabled.
	// +optional
	MonitoringNamespaceSelector *metav1.LabelSelector `json:"monitoringNamespaceSelector,omitempty"`
}

// MemberStatus is one observed Valkey process.
type MemberStatus struct {
	// name of the pod.
	// +required
	Name string `json:"name"`

	// role as the process reports it.
	// +optional
	// +kubebuilder:validation:Enum=primary;replica;unknown
	Role string `json:"role,omitempty"`

	// version the process actually runs, which during an upgrade differs from the spec.
	// +optional
	Version string `json:"version,omitempty"`

	// ready is true when the process answers and is in sync.
	// +optional
	Ready bool `json:"ready"`
}

// BackupStatus reports the last backup run.
type BackupStatus struct {
	// lastSnapshotKey is the object key of the most recent successful snapshot.
	// +optional
	LastSnapshotKey string `json:"lastSnapshotKey,omitempty"`

	// lastSuccessTime is when that snapshot completed.
	// +optional
	LastSuccessTime *metav1.Time `json:"lastSuccessTime,omitempty"`

	// lastFailureMessage is why the most recent attempt failed, cleared on the next success.
	// +optional
	LastFailureMessage string `json:"lastFailureMessage,omitempty"`
}

// PodDisruptionBudgetValue is the computed budget the operator applied, surfaced so an operator
// can see what a drain is allowed to do without reading another object.
type PodDisruptionBudgetValue struct {
	// minAvailable the operator set.
	// +optional
	MinAvailable *intstr.IntOrString `json:"minAvailable,omitempty"`
}

// ValkeyCommonSpec holds the fields that mean the same thing in all three topologies. It is
// embedded rather than copied, so a field cannot drift between the kinds.
type ValkeyCommonSpec struct {
	// version is the Valkey version to run. Only the 8 and 9 lines are supported; anything else
	// is rejected by the API server rather than failing later in a pod.
	// +required
	// +kubebuilder:validation:Pattern=`^(8|9)\.[0-9]+(\.[0-9]+)?$`
	Version string `json:"version"`

	// image overrides the image the version would select. Set it for a mirror or a private
	// registry, not to run a different version than spec.version claims. The backup dump runs
	// from this image and starts valkey-cli through /bin/sh, so the image must provide a shell.
	// +optional
	Image string `json:"image,omitempty"`

	// imagePullSecrets for a private registry.
	// +optional
	// +listType=atomic
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// resources requested per Valkey member. A memory request below maxmemory is how an instance
	// gets itself OOM killed, so the operator sets maxmemory to 80 percent of the memory limit.
	// Without a memory limit it sets no maxmemory.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitzero"`

	// maxmemoryPolicy decides what Valkey does when the derived maxmemory is reached. The default
	// noeviction turns a full instance into write errors, which suits a data store whose contents
	// must not vanish. For a cache, choose an eviction policy such as allkeys-lru. The policy
	// applies only when maxmemory is set, which needs a memory limit in resources.
	// +optional
	// +kubebuilder:default=noeviction
	// +kubebuilder:validation:Enum=noeviction;allkeys-lru;allkeys-lfu;allkeys-random;volatile-lru;volatile-lfu;volatile-random;volatile-ttl
	MaxMemoryPolicy string `json:"maxmemoryPolicy,omitempty"`

	// config are valkey.conf directives merged over what the operator renders. Keys the operator
	// owns, such as the port, the cluster and replication settings and the TLS paths, are
	// rejected rather than silently ignored.
	// +optional
	Config map[string]string `json:"config,omitempty"`

	// persistence decides whether data survives a reschedule.
	// +optional
	Persistence PersistenceSpec `json:"persistence,omitzero"`

	// auth is the client password. On by default.
	// +optional
	// +kubebuilder:default={}
	Auth AuthSpec `json:"auth,omitzero"`

	// tls is transport encryption.
	// +optional
	TLS TLSSpec `json:"tls,omitzero"`

	// metrics is the Prometheus exporter.
	// +optional
	Metrics MetricsSpec `json:"metrics,omitzero"`

	// networkPolicy limits who can reach the pods. Off by default.
	// +optional
	NetworkPolicy NetworkPolicySpec `json:"networkPolicy,omitzero"`

	// backup schedules snapshots to object storage.
	// +optional
	Backup BackupSpec `json:"backup,omitzero"`

	// restore seeds this resource from a snapshot on first start. Ignored once the data
	// directory is populated.
	// +optional
	Restore *RestoreSpec `json:"restore,omitempty"`

	// placement controls scheduling and the disruption budget.
	// +optional
	// +kubebuilder:default={}
	Placement PlacementSpec `json:"placement,omitzero"`

	// upgradeStrategy selects how a version change is rolled out.
	// +optional
	// +kubebuilder:default=RollingFailover
	UpgradeStrategy UpgradeStrategy `json:"upgradeStrategy,omitempty"`

	// serviceAccountName for the member pods. Empty uses the namespace default.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// podAnnotations added to every member pod.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// podLabels added to every member pod.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`
}

// ValkeyCommonStatus holds the observed state every topology reports. Status is observed state
// only and is never read back as an input to the next reconcile.
type ValkeyCommonStatus struct {
	// observedGeneration is the generation of the spec this status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions is the current state. Ready summarises; the others cover one phase each.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// members is every Valkey process the operator could reach, with the role and version it
	// actually reports.
	// +optional
	// +listType=atomic
	Members []MemberStatus `json:"members,omitempty"`

	// authSecretName is the Secret holding the password, whether it was referenced or generated.
	// +optional
	AuthSecretName string `json:"authSecretName,omitempty"`

	// persistent is false when the members run on emptyDir, so the absence of durable storage is
	// visible without reading the spec.
	// +optional
	Persistent bool `json:"persistent"`

	// backup reports the last backup run.
	// +optional
	Backup *BackupStatus `json:"backup,omitempty"`

	// disruptionBudget is the budget the operator applied.
	// +optional
	DisruptionBudget *PodDisruptionBudgetValue `json:"disruptionBudget,omitempty"`
}
