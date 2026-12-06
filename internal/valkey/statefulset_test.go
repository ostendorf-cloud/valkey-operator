// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func baseOptions() MemberOptions {
	return MemberOptions{
		Instance:   "cache",
		Namespace:  "data",
		Topology:   TopologySentinel,
		Replicas:   3,
		ConfigHash: "abc123",
		Spec: valkeyv1alpha1.ValkeyCommonSpec{
			Version: "9.1",
		},
	}
}

func container(set *appsv1.StatefulSet, name string) *corev1.Container {
	for i := range set.Spec.Template.Spec.Containers {
		if set.Spec.Template.Spec.Containers[i].Name == name {
			return &set.Spec.Template.Spec.Containers[i]
		}
	}
	return nil
}

func volume(set *appsv1.StatefulSet, name string) *corev1.Volume {
	for i := range set.Spec.Template.Spec.Volumes {
		if set.Spec.Template.Spec.Volumes[i].Name == name {
			return &set.Spec.Template.Spec.Volumes[i]
		}
	}
	return nil
}

func TestMemberStatefulSetUsesOnDelete(t *testing.T) {
	// The operator has to fail a primary over before its pod restarts. The StatefulSet
	// controller knows nothing about that, so the rollout order belongs to the reconciler.
	set := MemberStatefulSet(baseOptions())

	if set.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		t.Errorf("UpdateStrategy = %q, want %q", set.Spec.UpdateStrategy.Type, appsv1.OnDeleteStatefulSetStrategyType)
	}
}

func TestMemberStatefulSetCarriesTheConfigHash(t *testing.T) {
	// A Secret change is invisible to the StatefulSet controller, so without this annotation
	// the members keep running the old configuration.
	first := MemberStatefulSet(baseOptions())

	opts := baseOptions()
	opts.ConfigHash = "def456"
	second := MemberStatefulSet(opts)

	key := "valkey.ostendorf.cloud/config-hash"
	if first.Spec.Template.Annotations[key] != "abc123" {
		t.Errorf("annotation = %q, want %q", first.Spec.Template.Annotations[key], "abc123")
	}
	if first.Spec.Template.Annotations[key] == second.Spec.Template.Annotations[key] {
		t.Error("a changed configuration must change the pod template")
	}
}

func TestMemberStatefulSetPersistence(t *testing.T) {
	t.Run("enabled gives a claim template and no emptyDir", func(t *testing.T) {
		opts := baseOptions()
		size := resource.MustParse("10Gi")
		opts.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{
			Enabled:          true,
			Size:             &size,
			StorageClassName: ptrTo("ceph-block"),
		}

		set := MemberStatefulSet(opts)

		if len(set.Spec.VolumeClaimTemplates) != 1 {
			t.Fatalf("got %d claim templates, want 1", len(set.Spec.VolumeClaimTemplates))
		}
		claim := set.Spec.VolumeClaimTemplates[0]
		if claim.Name != volumeData {
			t.Errorf("claim name = %q, want %q", claim.Name, volumeData)
		}
		if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(size) != 0 {
			t.Errorf("size = %v, want %v", &got, &size)
		}
		if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "ceph-block" {
			t.Errorf("storageClassName = %v, want ceph-block", claim.Spec.StorageClassName)
		}
		if volume(set, volumeData) != nil {
			t.Error("a claim template and an emptyDir for the same name would conflict")
		}
	})

	t.Run("disabled gives an emptyDir and no claim template", func(t *testing.T) {
		set := MemberStatefulSet(baseOptions())

		if len(set.Spec.VolumeClaimTemplates) != 0 {
			t.Errorf("got %d claim templates, want none", len(set.Spec.VolumeClaimTemplates))
		}
		data := volume(set, volumeData)
		if data == nil || data.EmptyDir == nil {
			t.Fatal("want an emptyDir data volume")
		}
	})

	t.Run("defaults to ReadWriteOnce", func(t *testing.T) {
		opts := baseOptions()
		size := resource.MustParse("1Gi")
		opts.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{Enabled: true, Size: &size}

		set := MemberStatefulSet(opts)
		modes := set.Spec.VolumeClaimTemplates[0].Spec.AccessModes
		if len(modes) != 1 || modes[0] != corev1.ReadWriteOnce {
			t.Errorf("accessModes = %v, want [ReadWriteOnce]", modes)
		}
	})
}

func TestMemberStatefulSetSecurityContext(t *testing.T) {
	set := MemberStatefulSet(baseOptions())

	pod := set.Spec.Template.Spec.SecurityContext
	if pod == nil {
		t.Fatal("no pod security context")
	}
	if pod.RunAsUser == nil || *pod.RunAsUser != RunAsUser {
		t.Errorf("runAsUser = %v, want %d", pod.RunAsUser, RunAsUser)
	}
	// Without fsGroup the volume belongs to root and the member cannot write its append only
	// file, which only surfaces once something is actually persisted.
	if pod.FSGroup == nil || *pod.FSGroup != RunAsGroup {
		t.Errorf("fsGroup = %v, want %d", pod.FSGroup, RunAsGroup)
	}
	if pod.RunAsNonRoot == nil || !*pod.RunAsNonRoot {
		t.Error("runAsNonRoot = false, want true")
	}

	c := container(set, containerValkey)
	if c == nil {
		t.Fatal("no valkey container")
	}
	if c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("readOnlyRootFilesystem = false, want true")
	}
	if c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Error("allowPrivilegeEscalation = true, want false")
	}
	if len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Errorf("capabilities.drop = %v, want [ALL]", c.SecurityContext.Capabilities.Drop)
	}
}

func TestMemberStatefulSetHasAScratchVolumeForTheReadOnlyRoot(t *testing.T) {
	set := MemberStatefulSet(baseOptions())
	if volume(set, volumeTmp) == nil {
		t.Error("a read only root filesystem needs a writable /tmp rather than being loosened")
	}
}

func TestMemberStatefulSetProbePortFollowsMutualTLS(t *testing.T) {
	tests := []struct {
		name     string
		tls      valkeyv1alpha1.TLSSpec
		wantPort int
	}{
		{
			name:     "plain",
			tls:      valkeyv1alpha1.TLSSpec{},
			wantPort: PortClient,
		},
		{
			name:     "tls keeps the plain port open",
			tls:      valkeyv1alpha1.TLSSpec{Enabled: true},
			wantPort: PortClient,
		},
		{
			// With the plain port closed, probing it reports every member as dead.
			name:     "mutual tls closes the plain port",
			tls:      valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true},
			wantPort: PortClientTLS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := baseOptions()
			opts.Spec.TLS = tt.tls

			c := container(MemberStatefulSet(opts), containerValkey)
			for name, probe := range map[string]*corev1.Probe{
				"startup":   c.StartupProbe,
				"liveness":  c.LivenessProbe,
				"readiness": c.ReadinessProbe,
			} {
				if probe.TCPSocket.Port.IntValue() != tt.wantPort {
					t.Errorf("%s probe port = %v, want %d", name, probe.TCPSocket.Port, tt.wantPort)
				}
			}
		})
	}
}

func TestMemberStatefulSetExporter(t *testing.T) {
	t.Run("absent by default", func(t *testing.T) {
		if container(MemberStatefulSet(baseOptions()), containerExporter) != nil {
			t.Error("the exporter must not be added unless metrics are enabled")
		}
	})

	t.Run("added when enabled", func(t *testing.T) {
		opts := baseOptions()
		opts.Spec.Metrics = valkeyv1alpha1.MetricsSpec{Enabled: true}

		c := container(MemberStatefulSet(opts), containerExporter)
		if c == nil {
			t.Fatal("no exporter container")
		}
		if c.Image != DefaultExporterImage {
			t.Errorf("image = %q, want %q", c.Image, DefaultExporterImage)
		}
		if len(c.Ports) != 1 || c.Ports[0].ContainerPort != int32(PortExporter) {
			t.Errorf("ports = %+v, want %d", c.Ports, PortExporter)
		}
	})
}

func envByName(c *corev1.Container) map[string]corev1.EnvVar {
	out := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		out[e.Name] = e
	}
	return out
}

func TestMemberStatefulSetExporterCredentials(t *testing.T) {
	tests := []struct {
		name         string
		auth         valkeyv1alpha1.AuthSpec
		tls          valkeyv1alpha1.TLSSpec
		wantSecret   string
		wantKey      string
		wantTLS      bool
		wantClientTL bool
	}{
		{name: "neither"},
		{
			name:       "auth only with the generated secret",
			auth:       valkeyv1alpha1.AuthSpec{Enabled: true},
			wantSecret: "cache-auth", wantKey: "password",
		},
		{
			name: "auth only with a referenced secret",
			auth: valkeyv1alpha1.AuthSpec{
				Enabled:     true,
				SecretRef:   &corev1.LocalObjectReference{Name: "mine"},
				PasswordKey: "pw",
			},
			wantSecret: "mine", wantKey: "pw",
		},
		{
			name:    "tls only",
			tls:     valkeyv1alpha1.TLSSpec{Enabled: true},
			wantTLS: true,
		},
		{
			name:    "tls with client certs",
			tls:     valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true},
			wantTLS: true, wantClientTL: true,
		},
		{
			name:       "both",
			auth:       valkeyv1alpha1.AuthSpec{Enabled: true},
			tls:        valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true},
			wantSecret: "cache-auth", wantKey: "password",
			wantTLS: true, wantClientTL: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := baseOptions()
			opts.Spec.Metrics = valkeyv1alpha1.MetricsSpec{Enabled: true}
			opts.Spec.Auth = tt.auth
			opts.Spec.TLS = tt.tls

			c := container(MemberStatefulSet(opts), containerExporter)
			if c == nil {
				t.Fatal("no exporter container")
			}
			env := envByName(c)

			pw, hasPW := env["REDIS_PASSWORD"]
			if hasPW != (tt.wantSecret != "") {
				t.Fatalf("REDIS_PASSWORD present = %v, want %v", hasPW, tt.wantSecret != "")
			}
			if hasPW {
				ref := pw.ValueFrom
				if pw.Value != "" || ref == nil || ref.SecretKeyRef == nil {
					t.Fatalf("REDIS_PASSWORD = %+v, want a secretKeyRef and no literal", pw)
				}
				if ref.SecretKeyRef.Name != tt.wantSecret || ref.SecretKeyRef.Key != tt.wantKey {
					t.Errorf("secretKeyRef = %s/%s, want %s/%s",
						ref.SecretKeyRef.Name, ref.SecretKeyRef.Key, tt.wantSecret, tt.wantKey)
				}
			}

			_, hasCA := env["REDIS_EXPORTER_TLS_CA_CERT_FILE"]
			_, hasCert := env["REDIS_EXPORTER_TLS_CLIENT_CERT_FILE"]
			_, hasKey := env["REDIS_EXPORTER_TLS_CLIENT_KEY_FILE"]
			if hasCA != tt.wantTLS {
				t.Errorf("CA file set = %v, want %v", hasCA, tt.wantTLS)
			}
			if hasCert != tt.wantClientTL || hasKey != tt.wantClientTL {
				t.Errorf("client cert set = %v, key set = %v, want %v", hasCert, hasKey, tt.wantClientTL)
			}
			if addr, ok := env["REDIS_ADDR"]; ok != tt.wantTLS {
				t.Errorf("REDIS_ADDR set = %v, want %v", ok, tt.wantTLS)
			} else if ok && !strings.HasPrefix(addr.Value, "rediss://") {
				t.Errorf("REDIS_ADDR = %q, want the rediss scheme", addr.Value)
			}

			mounted := false
			for _, m := range c.VolumeMounts {
				if m.Name == volumeTLS && m.MountPath == TLSDir && m.ReadOnly {
					mounted = true
				}
			}
			if mounted != tt.wantTLS {
				t.Errorf("tls mounted = %v, want %v", mounted, tt.wantTLS)
			}

			if len(c.Args) != 0 || len(c.Command) != 0 {
				t.Errorf("command %v args %v, want none", c.Command, c.Args)
			}
		})
	}
}

func TestMemberStatefulSetClusterBusPort(t *testing.T) {
	// With tls-cluster the bus is the TLS port plus 10000.
	tests := []struct {
		name string
		tls  bool
		want int32
	}{
		{name: "plain", want: 16379},
		{name: "tls", tls: true, want: 16380},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := baseOptions()
			opts.Topology = TopologyCluster
			opts.Spec.TLS.Enabled = tt.tls

			c := container(MemberStatefulSet(opts), containerValkey)
			for _, port := range c.Ports {
				if port.Name == PortNameBus {
					if port.ContainerPort != tt.want {
						t.Errorf("bus port = %d, want %d", port.ContainerPort, tt.want)
					}
					return
				}
			}
			t.Error("cluster mode needs the bus port")
		})
	}
}

func TestMemberStatefulSetTLSSecret(t *testing.T) {
	t.Run("a referenced secret is used", func(t *testing.T) {
		opts := baseOptions()
		opts.Spec.TLS = valkeyv1alpha1.TLSSpec{
			Enabled:   true,
			SecretRef: &corev1.LocalObjectReference{Name: "own-cert"},
		}

		v := volume(MemberStatefulSet(opts), volumeTLS)
		if v == nil || v.Secret.SecretName != "own-cert" {
			t.Errorf("tls volume = %+v, want the referenced secret", v)
		}
	})

	t.Run("an issuer means the operator owns the secret", func(t *testing.T) {
		opts := baseOptions()
		opts.Spec.TLS = valkeyv1alpha1.TLSSpec{
			Enabled:   true,
			IssuerRef: &valkeyv1alpha1.IssuerReference{Name: "ca-issuer"},
		}

		v := volume(MemberStatefulSet(opts), volumeTLS)
		if v == nil || v.Secret.SecretName != TLSSecretName("cache") {
			t.Errorf("tls volume = %+v, want %q", v, TLSSecretName("cache"))
		}
	})

	t.Run("no tls volume when tls is off", func(t *testing.T) {
		if volume(MemberStatefulSet(baseOptions()), volumeTLS) != nil {
			t.Error("a tls volume without tls would mount a secret that does not exist")
		}
	})
}

func TestMemberStatefulSetMountsConfigReadOnlyAtTheExpectedPath(t *testing.T) {
	c := container(MemberStatefulSet(baseOptions()), containerValkey)

	var found bool
	for _, mount := range c.VolumeMounts {
		if mount.Name != volumeConfig {
			continue
		}
		found = true
		if mount.MountPath != ConfigDir {
			t.Errorf("config mount path = %q, want %q", mount.MountPath, ConfigDir)
		}
		if !mount.ReadOnly {
			t.Error("the configuration is not rewritten by the member, so it mounts read only")
		}
	}
	if !found {
		t.Fatal("no config mount")
	}

	// The command has to name the file, otherwise valkey-server starts on its own defaults and
	// ignores everything the operator rendered.
	want := ConfigDir + "/" + ConfigFile
	if len(c.Command) != 2 || c.Command[1] != want {
		t.Errorf("command = %v, want it to end in %q", c.Command, want)
	}
}

func TestMemberStatefulSetMountPathsDoNotNest(t *testing.T) {
	// Nesting one Secret mount inside another shadows the outer one's content at that path.
	opts := baseOptions()
	opts.Spec.TLS = valkeyv1alpha1.TLSSpec{Enabled: true, SecretRef: &corev1.LocalObjectReference{Name: "own-cert"}}

	c := container(MemberStatefulSet(opts), containerValkey)
	paths := make([]string, 0, len(c.VolumeMounts))
	for _, mount := range c.VolumeMounts {
		paths = append(paths, mount.MountPath)
	}

	for _, outer := range paths {
		for _, inner := range paths {
			if outer == inner {
				continue
			}
			if len(inner) > len(outer) && inner[:len(outer)+1] == outer+"/" {
				t.Errorf("%q is nested inside %q", inner, outer)
			}
		}
	}
}

func TestMemberStatefulSetShardLabels(t *testing.T) {
	opts := baseOptions()
	opts.Topology = TopologyCluster
	opts.Name = ShardName("cache", 2)
	shard := int32(2)
	opts.Shard = &shard

	set := MemberStatefulSet(opts)

	if set.Name != "cache-shard-2" {
		t.Errorf("Name = %q, want %q", set.Name, "cache-shard-2")
	}
	if set.Spec.Selector.MatchLabels[LabelShard] != "2" {
		t.Errorf("shard selector = %q, want %q", set.Spec.Selector.MatchLabels[LabelShard], "2")
	}
	if set.Spec.Template.Labels[LabelShard] != "2" {
		t.Errorf("shard pod label = %q, want %q", set.Spec.Template.Labels[LabelShard], "2")
	}
}

func TestMemberStatefulSetServiceNameIsTheHeadlessOne(t *testing.T) {
	// A StatefulSet gives its pods DNS through this Service. Pointing it at the client Service
	// would mean no per pod DNS, and replication addresses members by exactly that.
	set := MemberStatefulSet(baseOptions())
	if set.Spec.ServiceName != HeadlessServiceName("cache") {
		t.Errorf("ServiceName = %q, want %q", set.Spec.ServiceName, HeadlessServiceName("cache"))
	}
}

func TestMemberStatefulSetPodLabelsCannotOverwriteTheSelector(t *testing.T) {
	opts := baseOptions()
	opts.Spec.PodLabels = map[string]string{LabelInstance: "someone-elses", "team": "platform"}

	set := MemberStatefulSet(opts)

	if set.Spec.Template.Labels[LabelInstance] != "cache" {
		t.Errorf("instance label = %q, want %q", set.Spec.Template.Labels[LabelInstance], "cache")
	}
	if set.Spec.Template.Labels["team"] != "platform" {
		t.Error("a user label was dropped")
	}
}

func TestMemberStatefulSetGracePeriodIsExplicit(t *testing.T) {
	// Valkey has to finish writing its append only file, so the default 30 seconds is not
	// inherited silently.
	set := MemberStatefulSet(baseOptions())
	if set.Spec.Template.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatal("TerminationGracePeriodSeconds = nil, want an explicit value")
	}
	if got := *set.Spec.Template.Spec.TerminationGracePeriodSeconds; got != 60 {
		t.Errorf("TerminationGracePeriodSeconds = %d, want 60", got)
	}
}

func ptrTo[T any](v T) *T { return &v }
