// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	_ "embed"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// Volume and container names. Fixed, because a rename would replace a pod's volumes on upgrade.
const (
	volumeConfig = "config"
	volumeData   = "data"
	volumeTLS    = "tls"
	volumeTmp    = "tmp"

	containerValkey   = "valkey"
	containerSentinel = "sentinel"
	containerExporter = "metrics"
)

// startMemberScript starts a standalone member, as a replica when the peers prove another member
// is the live primary. The script carries the reasoning.
//
//go:embed scripts/start-member.sh
var startMemberScript string

const (
	// startConfigFile is the writable copy of the configuration the script appends to. On the
	// tmp volume, because the root filesystem is read only.
	startConfigFile = "/tmp/" + ConfigFile

	// startMaxOrdinal is the highest ordinal a standalone member can have: the CRD allows at
	// most 16 replicas next to the primary. Fixed rather than derived from the replica count,
	// because the count would land in the pod template and every scale would roll every member.
	startMaxOrdinal = 16

	// startWaitSeconds bounds the wait for a replica that names the starting member as its
	// primary to be promoted. The operator promotes on the first pass that finds no primary. A
	// pod event starts that pass within seconds, and the settled requeue of 30 seconds starts it
	// when the event is missed. 120 seconds covers a missed event and a slow pass several times
	// over. When no promotion comes, for example while the operator is down, the member starts
	// as a primary after it.
	startWaitSeconds = 120
	startPollSeconds = 2

	// startAskSeconds bounds one INFO call to one peer, so a peer that accepts the connection
	// and never answers cannot hold the start.
	startAskSeconds = 5

	// startProbeSeconds is the longest the script can run before valkey-server starts: the wait,
	// one pause, and one more round that asks every other ordinal at the full per call bound.
	// The startup probe gets this on top, so the wait never eats the time the append only file
	// needs to load, and a member that waited in vain is not killed and sent into the same wait
	// again.
	startProbeSeconds = startWaitSeconds + startPollSeconds + startMaxOrdinal*startAskSeconds

	// Period and failure threshold of the member startup probe: 300 seconds for loading the
	// data.
	startupProbePeriod    = 5
	startupProbeThreshold = 60
)

// MemberOptions is everything the StatefulSet of one member set needs. The reconciler assembles it
// so this builder stays a pure function of its input and can be asserted on without a cluster.
type MemberOptions struct {
	// Instance is the resource name, Namespace its namespace.
	Instance  string
	Namespace string
	// Topology the members belong to.
	Topology Topology
	// Name overrides the StatefulSet name, used by cluster mode where one resource owns one
	// StatefulSet per shard. Empty falls back to the members name.
	Name string
	// Shard is set in cluster mode and lands in the labels, so a Service can target one shard.
	Shard *int32

	// Replicas is the pod count of this StatefulSet.
	Replicas int32

	// Spec carries the user supplied configuration.
	Spec valkeyv1alpha1.ValkeyCommonSpec

	// ConfigHash is the hash of the rendered configuration. It goes on the pod template as an
	// annotation, which is what makes a configuration change roll the pods: the Secret content
	// alone is invisible to the StatefulSet controller.
	ConfigHash string

	// Labels for the objects, Selector for the pods.
	Labels map[string]string
}

func (o MemberOptions) name() string {
	if o.Name != "" {
		return o.Name
	}
	return MembersName(o.Instance)
}

func (o MemberOptions) selector() map[string]string {
	labels := SelectorLabels(o.Instance, o.Topology, ComponentValkey)
	if o.Shard != nil {
		labels[LabelShard] = itoa32(*o.Shard)
	}
	return labels
}

// MemberStatefulSet builds the StatefulSet carrying the Valkey members.
func MemberStatefulSet(o MemberOptions) *appsv1.StatefulSet {
	selector := o.selector()

	podLabels := make(map[string]string, len(o.Spec.PodLabels)+len(selector)+1)
	for key, value := range o.Spec.PodLabels {
		podLabels[key] = value
	}
	for key, value := range selector {
		podLabels[key] = value
	}
	if o.Spec.Version != "" {
		podLabels[LabelVersion] = o.Spec.Version
	}

	annotations := make(map[string]string, len(o.Spec.PodAnnotations)+1)
	for key, value := range o.Spec.PodAnnotations {
		annotations[key] = value
	}
	// Without this the StatefulSet controller sees no change when only the configuration moved,
	// and the members keep running the old file until something else restarts them.
	annotations["valkey.ostendorf.cloud/config-hash"] = o.ConfigHash

	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      o.name(),
			Namespace: o.Namespace,
			Labels:    o.Labels,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:            ptr.To(o.Replicas),
			ServiceName:         HeadlessServiceName(o.Instance),
			Selector:            &metav1.LabelSelector{MatchLabels: selector},
			PodManagementPolicy: appsv1.ParallelPodManagement,
			// The operator drives the rollout itself: a version change has to fail the primary
			// over before its pod restarts, which the StatefulSet controller knows nothing
			// about. OnDelete hands that order to the reconciler.
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.OnDeleteStatefulSetStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: annotations,
				},
				Spec: o.podSpec(),
			},
		},
	}

	if o.Spec.Persistence.Enabled {
		set.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{dataClaim(o.Spec.Persistence, o.Labels)}
	}

	return set
}

func (o MemberOptions) podSpec() corev1.PodSpec {
	spec := corev1.PodSpec{
		ServiceAccountName: o.Spec.ServiceAccountName,
		ImagePullSecrets:   o.Spec.ImagePullSecrets,
		NodeSelector:       o.Spec.Placement.NodeSelector,
		Tolerations:        o.Spec.Placement.Tolerations,
		Affinity:           Affinity(o.Spec.Placement, o.Instance, o.Topology, ComponentValkey),
		TopologySpreadConstraints: TopologySpread(
			o.Spec.Placement, o.Instance, o.Topology, ComponentValkey,
		),
		SecurityContext: podSecurityContext(),
		Volumes:         o.volumes(),
		InitContainers:  o.initContainers(),
		Containers:      o.containers(),
		// Valkey has to finish writing its append only file. The default 30 seconds is enough
		// for a cache and short for a large data set, which is why it is explicit rather than
		// inherited.
		TerminationGracePeriodSeconds: ptr.To(int64(60)),
	}
	return spec
}

// initContainers seeds the data directory before Valkey starts, when the spec asks for it.
//
// It stays in the pod template after the restore has happened rather than being removed once the
// data is there: the script does nothing on a directory that holds anything, and taking the
// container out again would roll every member a second time for no gain.
func (o MemberOptions) initContainers() []corev1.Container {
	if o.Spec.Restore == nil {
		return nil
	}
	return []corev1.Container{
		RestoreInitContainer(
			o.Instance, *o.Spec.Restore, o.Spec.Backup.UploaderImage,
			o.Spec.Persistence.Enabled && o.Spec.Persistence.AppendOnly,
		),
	}
}

func (o MemberOptions) containers() []corev1.Container {
	containers := []corev1.Container{o.valkeyContainer()}
	if o.Spec.Metrics.Enabled {
		containers = append(containers, o.exporterContainer())
	}
	return containers
}

func (o MemberOptions) valkeyContainer() corev1.Container {
	ports := []corev1.ContainerPort{{
		Name:          PortNameClient,
		ContainerPort: int32(PortClient),
		Protocol:      corev1.ProtocolTCP,
	}}
	if o.Spec.TLS.Enabled {
		ports = append(ports, corev1.ContainerPort{
			Name:          PortNameClientTLS,
			ContainerPort: int32(PortClientTLS),
			Protocol:      corev1.ProtocolTCP,
		})
	}
	if o.Topology == TopologyCluster {
		ports = append(ports, corev1.ContainerPort{
			Name:          PortNameBus,
			ContainerPort: MemberBusPort(o.Spec.TLS.Enabled),
			Protocol:      corev1.ProtocolTCP,
		})
	}

	// The probe port follows the port that is actually open: with mutual TLS the plain port is
	// closed, so probing it would report every member as dead.
	probePort := PortClient
	if o.Spec.TLS.Enabled && o.Spec.TLS.RequireClientCerts {
		probePort = PortClientTLS
	}

	command := []string{"valkey-server", ConfigDir + "/" + ConfigFile}
	var env []corev1.EnvVar
	startupThreshold := int32(startupProbeThreshold)
	if o.startsAsReplica() {
		command = []string{"sh", "-c", startMemberScript}
		env = o.startEnv()
		// Rounded up, so the probe never ends before the script's bound.
		startupThreshold += (startProbeSeconds + startupProbePeriod - 1) / startupProbePeriod
	}

	return corev1.Container{
		Name:            containerValkey,
		Image:           Image(o.Spec.Version, o.Spec.Image),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         command,
		Env:             env,
		Ports:           ports,
		Resources:       o.Spec.Resources,
		VolumeMounts:    o.volumeMounts(),
		SecurityContext: containerSecurityContext(),
		// A TCP probe needs no credential and cannot be fooled by a password error. Whether a
		// replica is actually in sync is the operator's judgement, made through the admin
		// protocol, not the kubelet's.
		StartupProbe: &corev1.Probe{
			ProbeHandler:     tcpProbe(probePort),
			PeriodSeconds:    startupProbePeriod,
			FailureThreshold: startupThreshold,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler:     tcpProbe(probePort),
			PeriodSeconds:    10,
			TimeoutSeconds:   3,
			FailureThreshold: 3,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:     tcpProbe(probePort),
			PeriodSeconds:    5,
			TimeoutSeconds:   3,
			FailureThreshold: 3,
		},
	}
}

// startsAsReplica reports whether a member decides at start time whether to follow a live
// primary.
//
// Standalone only: the sentinels demote a returning primary themselves, and cluster members follow
// the cluster protocol. With the append only file on only, because that is where a restarted
// primary is told apart from a live one, see start-member.sh. Without persistence a member
// restarts empty and the operator attaches it anyway.
func (o MemberOptions) startsAsReplica() bool {
	return o.Topology == TopologyStandalone && o.Spec.Persistence.Enabled && o.Spec.Persistence.AppendOnly
}

// startEnv is the input of start-member.sh. None of it depends on the replica count, so scaling
// leaves the pod template alone.
func (o MemberOptions) startEnv() []corev1.EnvVar {
	port := PortClient
	if o.Spec.TLS.Enabled {
		// The port every caller uses with TLS on, the replication link included, because the
		// members carry tls-replication.
		port = PortClientTLS
	}

	headless := HeadlessServiceName(o.Instance)
	env := []corev1.EnvVar{
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			},
		},
		{Name: "STATEFULSET", Value: o.name()},
		// Cut from PodFQDN so the replicaof line names the primary exactly as the operator
		// does. The reconciler compares that string, and any other spelling of the same host
		// would make it point the member at its primary again on every pass.
		{Name: "PEER_DOMAIN", Value: strings.TrimPrefix(PodFQDN("", headless, o.Namespace), ".")},
		{Name: "PORT", Value: strconv.Itoa(port)},
		{Name: "CONFIG_SOURCE", Value: ConfigDir + "/" + ConfigFile},
		{Name: "CONFIG_FILE", Value: startConfigFile},
		{Name: "MAX_ORDINAL", Value: strconv.Itoa(startMaxOrdinal)},
		{Name: "WAIT_SECONDS", Value: strconv.Itoa(startWaitSeconds)},
		{Name: "POLL_SECONDS", Value: strconv.Itoa(startPollSeconds)},
		{Name: "ASK_SECONDS", Value: strconv.Itoa(startAskSeconds)},
	}

	if o.Spec.TLS.Enabled {
		env = append(env,
			corev1.EnvVar{Name: "TLS", Value: "yes"},
			corev1.EnvVar{Name: "TLS_DIR", Value: TLSDir},
		)
		// A client certificate only where the members demand one, as the operator's own client
		// does.
		if o.Spec.TLS.RequireClientCerts {
			env = append(env, corev1.EnvVar{Name: "TLS_CLIENT_CERT", Value: "yes"})
		}
	}

	if o.Spec.Auth.Enabled {
		// From the Secret, so the password is in neither the pod spec nor the argument list.
		name, key := o.authSecret()
		env = append(env,
			corev1.EnvVar{Name: "VALKEYCLI_AUTH", ValueFrom: secretRef(name, key)},
			corev1.EnvVar{Name: "REDISCLI_AUTH", ValueFrom: secretRef(name, key)},
		)
	}

	return env
}

func (o MemberOptions) volumes() []corev1.Volume {
	volumes := []corev1.Volume{
		{
			Name: volumeConfig,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  ConfigSecretName(o.Instance),
					DefaultMode: ptr.To(int32(0o400)),
				},
			},
		},
		// The root filesystem is read only, so anything that wants a scratch path gets one here
		// rather than by loosening that.
		{
			Name:         volumeTmp,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}

	if !o.Spec.Persistence.Enabled {
		// No claim template, so the data directory is an emptyDir and the member starts empty
		// after a reschedule. The status says so, which is the point of reporting it.
		volumes = append(volumes, corev1.Volume{
			Name:         volumeData,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
	}

	if o.Spec.TLS.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: volumeTLS,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  o.tlsSecretName(),
					DefaultMode: ptr.To(int32(0o400)),
				},
			},
		})
	}

	if o.Spec.Restore != nil {
		// The same ConfigMap the backup jobs mount, which is why the reconciler applies it for a
		// restore as well and not only when a schedule exists.
		volumes = append(volumes, corev1.Volume{
			Name: volumeScripts,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: ScriptsConfigMapName(o.Instance),
					},
					DefaultMode: ptr.To(int32(0o555)),
				},
			},
		})
	}

	return volumes
}

func (o MemberOptions) tlsSecretName() string {
	if o.Spec.TLS.SecretRef != nil {
		return o.Spec.TLS.SecretRef.Name
	}
	return TLSSecretName(o.Instance)
}

func (o MemberOptions) volumeMounts() []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{Name: volumeConfig, MountPath: ConfigDir, ReadOnly: true},
		{Name: volumeData, MountPath: DataDir},
		{Name: volumeTmp, MountPath: "/tmp"},
	}
	if o.Spec.TLS.Enabled {
		mounts = append(mounts, corev1.VolumeMount{Name: volumeTLS, MountPath: TLSDir, ReadOnly: true})
	}
	return mounts
}

func dataClaim(spec valkeyv1alpha1.PersistenceSpec, labels map[string]string) corev1.PersistentVolumeClaim {
	accessModes := spec.AccessModes
	if len(accessModes) == 0 {
		accessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}

	size := resource.MustParse("8Gi")
	if spec.Size != nil {
		size = *spec.Size
	}

	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:   volumeData,
			Labels: labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      accessModes,
			StorageClassName: spec.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
}

// authSecret returns the Secret name and key holding the password, mirroring how the controller
// resolves them: a referenced Secret, else the generated one, and the default key when unset.
func (o MemberOptions) authSecret() (name, key string) {
	key = o.Spec.Auth.PasswordKey
	if key == "" {
		key = "password"
	}
	if o.Spec.Auth.SecretRef != nil {
		return o.Spec.Auth.SecretRef.Name, key
	}
	return AuthSecretName(o.Instance), key
}

// exporterContainer builds the redis_exporter sidecar.
//
// The variable names below come from the redis_exporter v1.94.0 README: REDIS_ADDR,
// REDIS_PASSWORD, REDIS_EXPORTER_TLS_CA_CERT_FILE, REDIS_EXPORTER_TLS_CLIENT_CERT_FILE and
// REDIS_EXPORTER_TLS_CLIENT_KEY_FILE. The exporter has no TLS switch: a rediss:// address turns it
// on. The password stays in an environment variable that references the Secret, so it never
// reaches the argument list.
func (o MemberOptions) exporterContainer() corev1.Container {
	spec := o.Spec.Metrics

	var env []corev1.EnvVar
	var mounts []corev1.VolumeMount

	if o.Spec.TLS.Enabled {
		// The serving certificate carries no localhost name, so the exporter dials the pod by the
		// wildcard headless name the certificate does cover. Kubernetes expands $(POD_NAME) from
		// the variable defined before it.
		env = append(env,
			corev1.EnvVar{
				Name: "POD_NAME",
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
				},
			},
			corev1.EnvVar{
				Name: "REDIS_ADDR",
				Value: "rediss://$(POD_NAME)." + HeadlessServiceName(o.Instance) + "." + o.Namespace +
					".svc." + ClusterDomain + ":" + strconv.Itoa(PortClientTLS),
			},
			corev1.EnvVar{Name: "REDIS_EXPORTER_TLS_CA_CERT_FILE", Value: TLSDir + "/ca.crt"},
		)
		if o.Spec.TLS.RequireClientCerts {
			env = append(env,
				corev1.EnvVar{Name: "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE", Value: TLSDir + "/tls.crt"},
				corev1.EnvVar{Name: "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE", Value: TLSDir + "/tls.key"},
			)
		}
		mounts = append(mounts, corev1.VolumeMount{Name: volumeTLS, MountPath: TLSDir, ReadOnly: true})
	}

	if o.Spec.Auth.Enabled {
		name, key := o.authSecret()
		env = append(env, corev1.EnvVar{Name: "REDIS_PASSWORD", ValueFrom: secretRef(name, key)})
	}

	return corev1.Container{
		Name:            containerExporter,
		Image:           ExporterImage(spec.Image),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             env,
		VolumeMounts:    mounts,
		Ports: []corev1.ContainerPort{{
			Name:          PortNameExporter,
			ContainerPort: int32(PortExporter),
			Protocol:      corev1.ProtocolTCP,
		}},
		Resources:       spec.Resources,
		SecurityContext: containerSecurityContext(),
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:     tcpProbe(PortExporter),
			PeriodSeconds:    10,
			FailureThreshold: 3,
		},
	}
}

func podSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot: ptr.To(true),
		RunAsUser:    ptr.To(RunAsUser),
		RunAsGroup:   ptr.To(RunAsGroup),
		// Without this the volume belongs to root and the member cannot write its append only
		// file, which only shows up once something is actually persisted.
		FSGroup:        ptr.To(RunAsGroup),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func containerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Privileged:               ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func tcpProbe(port int) corev1.ProbeHandler {
	return corev1.ProbeHandler{
		TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(port)},
	}
}

func itoa32(v int32) string {
	return strconv.FormatInt(int64(v), 10)
}
