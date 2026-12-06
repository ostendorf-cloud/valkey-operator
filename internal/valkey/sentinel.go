// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// SentinelConfigFile is the file name inside the Secret and, after the init container copies it,
// inside the writable directory.
const SentinelConfigFile = "sentinel.conf"

// SentinelWorkDir is where the writable copy of the configuration lives. Sentinel rewrites its own
// configuration file whenever the topology changes, so it cannot run from the read only Secret
// mount the way a member does.
const SentinelWorkDir = "/var/lib/valkey-sentinel"

// PrimaryGroupName is the name sentinel knows the primary by. One instance owns one group, so the
// resource name is unambiguous.
func PrimaryGroupName(instance string) string { return instance }

// SentinelSettings is what the operator decides about a sentinel's configuration.
type SentinelSettings struct {
	// GroupName is the name the primary is monitored under.
	GroupName string
	// PrimaryHost and PrimaryPort are the current primary. Sentinel discovers a change itself
	// afterwards, so this is only the starting point.
	PrimaryHost string
	PrimaryPort int
	// Quorum is how many sentinels must agree before a failover starts.
	Quorum int32
	// DownAfterMilliseconds and FailoverTimeoutMilliseconds tune the detection and the attempt.
	DownAfterMilliseconds       int32
	FailoverTimeoutMilliseconds int32
	// Password authenticates sentinel against the members and the members against each other.
	Password string
	// TLS serves the sentinel TLS port and closes the plain one.
	TLS bool
	// RequireClientCerts demands a certificate from whoever connects. Rendered explicitly
	// because the directive defaults to yes: a sentinel left to that default refuses every
	// client that presents none, the operator included, and answers with a reset that looks
	// like a process that is not there.
	RequireClientCerts bool
	// Overrides are user supplied directives, already validated.
	Overrides map[string]string
}

// String keeps the password out of %v and %s. RenderSentinel reads the field itself and is not
// affected.
func (s SentinelSettings) String() string {
	// A type without the methods, so formatting it does not call String again.
	type plain SentinelSettings
	shown := plain(s)
	shown.Password = RedactPassword(s.Password)
	return fmt.Sprintf("SentinelSettings%+v", shown)
}

// GoString keeps the password out of %#v.
func (s SentinelSettings) GoString() string { return s.String() }

// LogValue keeps the password out of a structured log record.
func (s SentinelSettings) LogValue() slog.Value { return slog.StringValue(s.String()) }

// RenderSentinel produces sentinel.conf. Deterministic for equal input, for the same reason the
// member configuration is.
//
// The monitor directive comes first on purpose: every other directive for a group is rejected by
// sentinel until it knows the group.
func RenderSentinel(s SentinelSettings) string {
	var b strings.Builder

	b.WriteString("# Managed by valkey-operator. Sentinel rewrites this file at runtime.\n")
	b.WriteString("# The copy under " + SentinelWorkDir + " is the one sentinel owns.\n\n")

	if s.TLS {
		// TLS only. Everything that talks to a sentinel can: the operator dials the TLS port
		// whenever an instance serves it, the members are reached over TLS by configuration, and
		// a client that discovers the primary through sentinel presents the same CA it needs for
		// the member anyway.
		b.WriteString("port 0\n")
		writeInt(&b, "tls-port", PortSentinelTLS)
		writeString(&b, "tls-auth-clients", boolWord(s.RequireClientCerts, "yes", "no"))
		writeString(&b, "tls-cert-file", TLSDir+"/tls.crt")
		writeString(&b, "tls-key-file", TLSDir+"/tls.key")
		writeString(&b, "tls-ca-cert-file", TLSDir+"/ca.crt")
		writeString(&b, "tls-replication", "yes")
	} else {
		writeInt(&b, "port", PortSentinel)
	}

	writeString(&b, "dir", SentinelWorkDir)
	writeString(&b, "bind", "* -::*")
	writeString(&b, "protected-mode", "no")

	// Without this sentinel refuses the monitor directive below and the process never starts:
	// resolve-hostnames defaults to no, and with it off an address is run through inet_pton
	// only, so the pod dns name a member is reachable by is rejected as malformed. With it on a
	// name that does not resolve yet is accepted and retried, which is what a member whose pod
	// is still starting needs. announce-hostnames then keeps names in what sentinel gossips and
	// reports, rather than pod ips that change on every restart.
	writeString(&b, "sentinel resolve-hostnames", "yes")
	writeString(&b, "sentinel announce-hostnames", "yes")

	// Must precede every other directive for this group.
	fmt.Fprintf(&b, "sentinel monitor %s %s %d %d\n",
		s.GroupName, s.PrimaryHost, s.PrimaryPort, s.Quorum)

	writeString(&b, "sentinel down-after-milliseconds "+s.GroupName,
		strconv.FormatInt(int64(s.DownAfterMilliseconds), 10))
	writeString(&b, "sentinel failover-timeout "+s.GroupName,
		strconv.FormatInt(int64(s.FailoverTimeoutMilliseconds), 10))
	writeString(&b, "sentinel parallel-syncs "+s.GroupName, "1")

	if s.Password != "" {
		writeString(&b, "sentinel auth-pass "+s.GroupName, s.Password)
	}

	// Sentinel resolves a primary by the address the members announce. In Kubernetes that has to
	// be the pod's own address, which is only known at runtime, so the init container appends
	// the announce directive to the copy it writes.
	b.WriteString("\n# sentinel announce-ip is appended by the init container from the pod ip\n")

	if len(s.Overrides) > 0 {
		b.WriteString("\n# spec.config\n")
		keys := make([]string, 0, len(s.Overrides))
		for key := range s.Overrides {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			writeString(&b, key, s.Overrides[key])
		}
	}

	return b.String()
}

// SentinelConfigSecret holds the rendered sentinel configuration.
func SentinelConfigSecret(instance, namespace, rendered string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SentinelName(instance) + "-config",
			Namespace: namespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			SentinelConfigFile: []byte(rendered),
		},
	}
}

// SentinelOptions is what the sentinel StatefulSet needs.
type SentinelOptions struct {
	Instance  string
	Namespace string

	// Replicas is the sentinel count.
	Replicas int32
	// Resources requested per sentinel pod. Sentinels hold no data.
	Resources corev1.ResourceRequirements

	// Spec carries the shared configuration, for the image, TLS and placement.
	Spec valkeyv1alpha1.ValkeyCommonSpec

	// ConfigHash rolls the pods when the rendered configuration changes.
	ConfigHash string

	Labels map[string]string
}

// SentinelStatefulSet builds the StatefulSet carrying the sentinel processes.
func SentinelStatefulSet(o SentinelOptions) *appsv1.StatefulSet {
	selector := SelectorLabels(o.Instance, TopologySentinel, ComponentSentinel)

	podLabels := make(map[string]string, len(o.Spec.PodLabels)+len(selector))
	for key, value := range o.Spec.PodLabels {
		podLabels[key] = value
	}
	for key, value := range selector {
		podLabels[key] = value
	}

	annotations := make(map[string]string, len(o.Spec.PodAnnotations)+1)
	for key, value := range o.Spec.PodAnnotations {
		annotations[key] = value
	}
	annotations["valkey.ostendorf.cloud/config-hash"] = o.ConfigHash

	configSecret := SentinelName(o.Instance) + "-config"

	volumes := []corev1.Volume{
		{
			Name: volumeConfig,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  configSecret,
					DefaultMode: ptr.To(int32(0o400)),
				},
			},
		},
		// Sentinel rewrites its configuration, so the file it runs from has to be writable.
		// Losing it on a restart is fine: the operator renders the group again and sentinel
		// rediscovers the topology from its peers.
		{
			Name:         volumeData,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		{
			Name:         volumeTmp,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}
	if o.Spec.TLS.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: volumeTLS,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  sentinelTLSSecret(o),
					DefaultMode: ptr.To(int32(0o400)),
				},
			},
		})
	}

	port := PortSentinel
	if o.Spec.TLS.Enabled {
		port = PortSentinelTLS
	}

	mounts := []corev1.VolumeMount{
		{Name: volumeConfig, MountPath: ConfigDir, ReadOnly: true},
		{Name: volumeData, MountPath: SentinelWorkDir},
		{Name: volumeTmp, MountPath: "/tmp"},
	}
	if o.Spec.TLS.Enabled {
		mounts = append(mounts, corev1.VolumeMount{Name: volumeTLS, MountPath: TLSDir, ReadOnly: true})
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SentinelName(o.Instance),
			Namespace: o.Namespace,
			Labels:    o.Labels,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    ptr.To(o.Replicas),
			ServiceName: SentinelServiceName(o.Instance),
			Selector:    &metav1.LabelSelector{MatchLabels: selector},
			// Sentinels form a quorum by talking to each other, so starting them one at a time
			// only delays the point where any of them is useful.
			PodManagementPolicy: appsv1.ParallelPodManagement,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:            o.Spec.ServiceAccountName,
					ImagePullSecrets:              o.Spec.ImagePullSecrets,
					NodeSelector:                  o.Spec.Placement.NodeSelector,
					Tolerations:                   o.Spec.Placement.Tolerations,
					Affinity:                      Affinity(o.Spec.Placement, o.Instance, TopologySentinel, ComponentSentinel),
					TopologySpreadConstraints:     TopologySpread(o.Spec.Placement, o.Instance, TopologySentinel, ComponentSentinel),
					SecurityContext:               podSecurityContext(),
					TerminationGracePeriodSeconds: ptr.To(int64(30)),
					Volumes:                       volumes,
					InitContainers:                []corev1.Container{sentinelInitContainer(o, mounts)},
					Containers: []corev1.Container{{
						Name:            containerSentinel,
						Image:           Image(o.Spec.Version, o.Spec.Image),
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command: []string{
							"valkey-sentinel",
							SentinelWorkDir + "/" + SentinelConfigFile,
						},
						Ports: []corev1.ContainerPort{{
							Name:          PortNameSentinel,
							ContainerPort: int32(port),
							Protocol:      corev1.ProtocolTCP,
						}},
						Resources:       o.Resources,
						VolumeMounts:    mounts,
						SecurityContext: containerSecurityContext(),
						StartupProbe: &corev1.Probe{
							ProbeHandler:     tcpProbe(port),
							PeriodSeconds:    5,
							FailureThreshold: 30,
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler:     tcpProbe(port),
							PeriodSeconds:    10,
							TimeoutSeconds:   3,
							FailureThreshold: 3,
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:     tcpProbe(port),
							PeriodSeconds:    5,
							TimeoutSeconds:   3,
							FailureThreshold: 3,
						},
					}},
				},
			},
		},
	}
}

// sentinelInitContainer copies the rendered configuration into the writable directory and appends
// the pod's own address.
//
// Sentinel has to announce an address its peers and clients can reach. Inside Kubernetes that is
// the pod ip, which is not known when the configuration is rendered, so it is appended here from
// the downward API rather than guessed at render time.
func sentinelInitContainer(o SentinelOptions, mounts []corev1.VolumeMount) corev1.Container {
	return corev1.Container{
		Name:            "render-config",
		Image:           Image(o.Spec.Version, o.Spec.Image),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sh", "-c"},
		Args: []string{
			"set -eu; " +
				"cp " + ConfigDir + "/" + SentinelConfigFile + " " + SentinelWorkDir + "/" + SentinelConfigFile + "; " +
				"chmod 0600 " + SentinelWorkDir + "/" + SentinelConfigFile + "; " +
				`printf 'sentinel announce-ip %s\nsentinel announce-port %d\n' "$POD_IP" ` +
				strconv.Itoa(sentinelAnnouncePort(o)) +
				" >> " + SentinelWorkDir + "/" + SentinelConfigFile,
		},
		Env: []corev1.EnvVar{{
			Name: "POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
			},
		}},
		VolumeMounts:    mounts,
		SecurityContext: containerSecurityContext(),
	}
}

func sentinelAnnouncePort(o SentinelOptions) int {
	if o.Spec.TLS.Enabled {
		return PortSentinelTLS
	}
	return PortSentinel
}

func sentinelTLSSecret(o SentinelOptions) string {
	if o.Spec.TLS.SecretRef != nil {
		return o.Spec.TLS.SecretRef.Name
	}
	return TLSSecretName(o.Instance)
}
