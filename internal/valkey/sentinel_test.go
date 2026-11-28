// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func sentinelSettings() SentinelSettings {
	return SentinelSettings{
		GroupName:                   "cache",
		PrimaryHost:                 "cache-0.cache-headless.data.svc.cluster.local",
		PrimaryPort:                 PortClient,
		Quorum:                      2,
		DownAfterMilliseconds:       5000,
		FailoverTimeoutMilliseconds: 60000,
	}
}

func TestRenderSentinelPutsMonitorFirst(t *testing.T) {
	// Sentinel rejects every other directive for a group until it knows the group, so the order
	// is load bearing rather than cosmetic.
	out := RenderSentinel(sentinelSettings())

	monitor := strings.Index(out, "sentinel monitor cache")
	if monitor < 0 {
		t.Fatalf("no monitor directive:\n%s", out)
	}

	for _, later := range []string{
		"sentinel down-after-milliseconds cache",
		"sentinel failover-timeout cache",
		"sentinel parallel-syncs cache",
	} {
		idx := strings.Index(out, later)
		if idx < 0 {
			t.Errorf("missing %q:\n%s", later, out)
			continue
		}
		if idx < monitor {
			t.Errorf("%q comes before the monitor directive, sentinel would reject it", later)
		}
	}
}

func TestRenderSentinelResolvesHostnames(t *testing.T) {
	// The monitor directive names a member by its pod dns name. resolve-hostnames defaults to
	// no, and with it off sentinel parses an address with inet_pton only, rejects the name and
	// refuses to start at all, which looks like no sentinel ever answering.
	out := RenderSentinel(sentinelSettings())

	for _, want := range []string{
		"sentinel resolve-hostnames yes",
		"sentinel announce-hostnames yes",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestRenderSentinelMonitorLine(t *testing.T) {
	out := RenderSentinel(sentinelSettings())

	want := "sentinel monitor cache cache-0.cache-headless.data.svc.cluster.local 6379 2"
	if !strings.Contains(out, want) {
		t.Errorf("missing %q:\n%s", want, out)
	}
}

func TestRenderSentinelAuth(t *testing.T) {
	settings := sentinelSettings()
	settings.Password = "hunter2"

	out := RenderSentinel(settings)
	if !strings.Contains(out, "sentinel auth-pass cache hunter2") {
		t.Errorf("missing the auth-pass directive:\n%s", out)
	}
}

func TestRenderSentinelWithoutAuthWritesNoAuthPass(t *testing.T) {
	if out := RenderSentinel(sentinelSettings()); strings.Contains(out, "auth-pass") {
		t.Errorf("unexpected auth-pass with no password:\n%s", out)
	}
}

func TestRenderSentinelTLS(t *testing.T) {
	settings := sentinelSettings()
	settings.TLS = true

	out := RenderSentinel(settings)
	for _, want := range []string{"port 0", "tls-port 26380", "tls-cert-file", "tls-replication yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}

	// Everything that talks to a sentinel under TLS can do TLS, the operator included, so there
	// is nothing left for the plain port to serve.
	if strings.Contains(out, "port 26379") {
		t.Errorf("the plain port is open where everything speaks tls:\n%s", out)
	}

	// The directive defaults to yes. Left out, a sentinel refuses every client that presents no
	// certificate, the operator included, and the reset it answers with looks like a process that
	// is not running.
	if !strings.Contains(out, "tls-auth-clients no") {
		t.Errorf("tls-auth-clients is not rendered, so the default demands a client certificate:\n%s", out)
	}

	t.Run("demanded where the spec asks for it", func(t *testing.T) {
		settings.RequireClientCerts = true

		if out := RenderSentinel(settings); !strings.Contains(out, "tls-auth-clients yes") {
			t.Errorf("no client certificate is demanded where the spec asks for one:\n%s", out)
		}
	})
}

func TestRenderSentinelIsDeterministic(t *testing.T) {
	settings := sentinelSettings()
	settings.Overrides = map[string]string{"zz": "1", "aa": "2", "mm": "3"}

	first := RenderSentinel(settings)
	for range 20 {
		if got := RenderSentinel(settings); got != first {
			t.Fatal("RenderSentinel() is not deterministic")
		}
	}
}

func TestRenderSentinelWorkDir(t *testing.T) {
	// Sentinel writes its state next to its configuration, so the dir has to be the writable
	// copy and not the read only mount.
	out := RenderSentinel(sentinelSettings())
	if !strings.Contains(out, "dir "+SentinelWorkDir) {
		t.Errorf("dir is not the writable directory:\n%s", out)
	}
	if strings.Contains(out, "dir "+ConfigDir+"\n") {
		t.Error("dir must not point at the read only config mount")
	}
}

func sentinelOptions() SentinelOptions {
	return SentinelOptions{
		Instance:   "cache",
		Namespace:  "data",
		Replicas:   3,
		ConfigHash: "abc123",
		Spec:       valkeyv1alpha1.ValkeyCommonSpec{Version: "9.1"},
	}
}

func initContainer(set *appsv1.StatefulSet, name string) *corev1.Container {
	for i := range set.Spec.Template.Spec.InitContainers {
		if set.Spec.Template.Spec.InitContainers[i].Name == name {
			return &set.Spec.Template.Spec.InitContainers[i]
		}
	}
	return nil
}

func TestSentinelStatefulSetRunsFromAWritableCopy(t *testing.T) {
	// Sentinel rewrites its own configuration file. Running it from the read only Secret mount
	// would have it fail the first time the topology changes.
	set := SentinelStatefulSet(sentinelOptions())

	c := set.Spec.Template.Spec.Containers[0]
	wantPath := SentinelWorkDir + "/" + SentinelConfigFile
	if len(c.Command) != 2 || c.Command[1] != wantPath {
		t.Errorf("command = %v, want it to run %q", c.Command, wantPath)
	}

	var writable bool
	for _, mount := range c.VolumeMounts {
		if mount.MountPath == SentinelWorkDir {
			writable = true
			if mount.ReadOnly {
				t.Error("the sentinel work directory must be writable")
			}
		}
	}
	if !writable {
		t.Error("no mount at the sentinel work directory")
	}
}

func TestSentinelInitContainerAnnouncesThePodIP(t *testing.T) {
	// Sentinel has to announce an address its peers can reach. The pod ip is only known at
	// runtime, so it comes from the downward API rather than being guessed at render time.
	init := initContainer(SentinelStatefulSet(sentinelOptions()), "render-config")
	if init == nil {
		t.Fatal("no render-config init container")
	}

	var found bool
	for _, env := range init.Env {
		if env.Name != "POD_IP" {
			continue
		}
		found = true
		if env.ValueFrom == nil || env.ValueFrom.FieldRef == nil {
			t.Fatal("POD_IP must come from the downward API")
		}
		if env.ValueFrom.FieldRef.FieldPath != "status.podIP" {
			t.Errorf("fieldPath = %q, want status.podIP", env.ValueFrom.FieldRef.FieldPath)
		}
	}
	if !found {
		t.Fatal("no POD_IP environment variable")
	}

	args := strings.Join(init.Args, " ")
	for _, want := range []string{"announce-ip", "announce-port", "$POD_IP", SentinelWorkDir} {
		if !strings.Contains(args, want) {
			t.Errorf("init args do not mention %q: %s", want, args)
		}
	}
}

func TestSentinelStatefulSetUsesRollingUpdate(t *testing.T) {
	// Unlike the members, sentinels carry no data and electing a primary does not depend on a
	// particular one, so the StatefulSet controller can roll them.
	set := SentinelStatefulSet(sentinelOptions())
	if set.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		t.Errorf("UpdateStrategy = %q, want %q", set.Spec.UpdateStrategy.Type, appsv1.RollingUpdateStatefulSetStrategyType)
	}
}

func TestSentinelStatefulSetTLSPort(t *testing.T) {
	tests := []struct {
		name     string
		tls      bool
		wantPort int32
	}{
		{name: "plain", tls: false, wantPort: int32(PortSentinel)},
		{name: "tls", tls: true, wantPort: int32(PortSentinelTLS)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := sentinelOptions()
			opts.Spec.TLS = valkeyv1alpha1.TLSSpec{Enabled: tt.tls, SecretRef: &corev1.LocalObjectReference{Name: "cert"}}

			set := SentinelStatefulSet(opts)
			c := set.Spec.Template.Spec.Containers[0]
			if c.Ports[0].ContainerPort != tt.wantPort {
				t.Errorf("port = %d, want %d", c.Ports[0].ContainerPort, tt.wantPort)
			}
			if c.StartupProbe.TCPSocket.Port.IntValue() != int(tt.wantPort) {
				t.Errorf("probe port = %v, want %d", c.StartupProbe.TCPSocket.Port, tt.wantPort)
			}
		})
	}
}

func TestSentinelStatefulSetUsesItsOwnService(t *testing.T) {
	set := SentinelStatefulSet(sentinelOptions())
	if set.Spec.ServiceName != SentinelServiceName("cache") {
		t.Errorf("ServiceName = %q, want %q", set.Spec.ServiceName, SentinelServiceName("cache"))
	}
	if set.Name != SentinelName("cache") {
		t.Errorf("Name = %q, want %q", set.Name, SentinelName("cache"))
	}
}

func TestSentinelStatefulSetSelectsOnlySentinels(t *testing.T) {
	set := SentinelStatefulSet(sentinelOptions())
	if set.Spec.Selector.MatchLabels[LabelComponent] != string(ComponentSentinel) {
		t.Errorf("component selector = %q, want %q", set.Spec.Selector.MatchLabels[LabelComponent], ComponentSentinel)
	}
}

func TestSentinelConfigSecret(t *testing.T) {
	rendered := RenderSentinel(sentinelSettings())
	secret := SentinelConfigSecret("cache", "data", rendered, nil)

	if string(secret.Data[SentinelConfigFile]) != rendered {
		t.Error("the rendered configuration was not stored under sentinel.conf")
	}
	if secret.Name == ConfigSecretName("cache") {
		t.Error("the sentinel config Secret must not collide with the member one")
	}
}

func TestSentinelStatefulSetCarriesTheConfigHash(t *testing.T) {
	set := SentinelStatefulSet(sentinelOptions())
	if set.Spec.Template.Annotations["valkey.ostendorf.cloud/config-hash"] != "abc123" {
		t.Error("the config hash is missing from the pod template")
	}
}
