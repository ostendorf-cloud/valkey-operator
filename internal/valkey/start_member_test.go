// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// standaloneAOF is a standalone instance with the append only file on, the CRD default and the
// only configuration start-member.sh runs in.
func standaloneAOF() MemberOptions {
	opts := baseOptions()
	opts.Topology = TopologyStandalone
	opts.Replicas = 2
	size := resource.MustParse("1Gi")
	opts.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{Enabled: true, Size: &size, AppendOnly: true}
	return opts
}

func TestMemberStartsThroughTheScriptOnlyWhereItCanDecide(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*MemberOptions)
		script bool
	}{
		{name: "standalone with the append only file", mutate: func(*MemberOptions) {}, script: true},
		{
			// A restarted primary restores its history from the RDB file and looks promoted.
			name:   "standalone with RDB only",
			mutate: func(o *MemberOptions) { o.Spec.Persistence.AppendOnly = false },
		},
		{
			name:   "standalone without persistence",
			mutate: func(o *MemberOptions) { o.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{} },
		},
		{name: "sentinel", mutate: func(o *MemberOptions) { o.Topology = TopologySentinel }},
		{name: "cluster", mutate: func(o *MemberOptions) { o.Topology = TopologyCluster }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := standaloneAOF()
			tc.mutate(&opts)
			c := container(MemberStatefulSet(opts), containerValkey)

			if tc.script {
				if len(c.Command) != 3 || c.Command[0] != "sh" || c.Command[2] != startMemberScript {
					t.Errorf("command = %v, want sh -c with start-member.sh", c.Command)
				}
				if envByName(c)["CONFIG_FILE"].Value != startConfigFile {
					t.Errorf("CONFIG_FILE = %q, want %q", envByName(c)["CONFIG_FILE"].Value, startConfigFile)
				}
				return
			}

			want := []string{"valkey-server", ConfigDir + "/" + ConfigFile}
			if strings.Join(c.Command, " ") != strings.Join(want, " ") {
				t.Errorf("command = %v, want %v unchanged", c.Command, want)
			}
			if len(c.Env) != 0 {
				t.Errorf("env = %v, want none", c.Env)
			}
		})
	}
}

func TestMemberStartTemplateIgnoresTheReplicaCount(t *testing.T) {
	// A peer list from the replica count would change the pod template on every scale, and the
	// rollout replaces every pod whose revision differs.
	small := standaloneAOF()
	small.Replicas = 1
	large := standaloneAOF()
	large.Replicas = 17

	if !equality.Semantic.DeepEqual(
		MemberStatefulSet(small).Spec.Template, MemberStatefulSet(large).Spec.Template,
	) {
		t.Error("scaling changed the pod template")
	}
}

func TestMemberStartTemplateIsStable(t *testing.T) {
	// The reconciler applies the StatefulSet on every pass. Equal input has to build an equal
	// object, or a pass with nothing to do would still write.
	if !equality.Semantic.DeepEqual(MemberStatefulSet(standaloneAOF()), MemberStatefulSet(standaloneAOF())) {
		t.Error("equal input built different StatefulSets")
	}
}

func TestMemberStartupProbeCoversTheWait(t *testing.T) {
	// Loading the data keeps its full 300 seconds. A member that waited in vain must not be
	// killed by the probe, or every restart repeats the wait and it never starts.
	budget := func(opts MemberOptions) int32 {
		probe := container(MemberStatefulSet(opts), containerValkey).StartupProbe
		return probe.PeriodSeconds * probe.FailureThreshold
	}

	plain := standaloneAOF()
	plain.Spec.Persistence.AppendOnly = false
	if got := budget(plain); got != 300 {
		t.Errorf("startup budget without the script = %ds, want 300", got)
	}

	// The wait, one pause and one more round over 16 peers at 5 seconds each.
	if got, want := budget(standaloneAOF()), int32(300+120+2+16*5); got < want {
		t.Errorf("startup budget with the script = %ds, want at least %ds", got, want)
	}
}

func TestMemberStartEnv(t *testing.T) {
	t.Run("peers are named as the reconciler names them", func(t *testing.T) {
		env := envByName(container(MemberStatefulSet(standaloneAOF()), containerValkey))

		host := env["STATEFULSET"].Value + "-1." + env["PEER_DOMAIN"].Value
		if want := PodFQDN(PodName(MembersName("cache"), 1), HeadlessServiceName("cache"), "data"); host != want {
			t.Errorf("peer host = %q, want %q", host, want)
		}
		if env["MAX_ORDINAL"].Value != "16" {
			t.Errorf("MAX_ORDINAL = %q, want 16 from the CRD maximum", env["MAX_ORDINAL"].Value)
		}
		if env["PORT"].Value != "6379" {
			t.Errorf("PORT = %q, want the plain port without TLS", env["PORT"].Value)
		}
		if _, ok := env["TLS"]; ok {
			t.Error("TLS set without TLS")
		}
	})

	t.Run("tls follows the instance settings", func(t *testing.T) {
		opts := standaloneAOF()
		opts.Spec.TLS = valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true}
		env := envByName(container(MemberStatefulSet(opts), containerValkey))

		for name, want := range map[string]string{
			"PORT": "6380", "TLS": "yes", "TLS_DIR": TLSDir, "TLS_CLIENT_CERT": "yes",
		} {
			if env[name].Value != want {
				t.Errorf("%s = %q, want %q", name, env[name].Value, want)
			}
		}
	})

	t.Run("no client certificate unless the members demand one", func(t *testing.T) {
		opts := standaloneAOF()
		opts.Spec.TLS = valkeyv1alpha1.TLSSpec{Enabled: true}
		if _, ok := envByName(container(MemberStatefulSet(opts), containerValkey))["TLS_CLIENT_CERT"]; ok {
			t.Error("TLS_CLIENT_CERT set although the members do not ask for a certificate")
		}
	})

	t.Run("the password is a secret reference", func(t *testing.T) {
		opts := standaloneAOF()
		opts.Spec.Auth = valkeyv1alpha1.AuthSpec{Enabled: true}
		c := container(MemberStatefulSet(opts), containerValkey)

		for _, name := range []string{"VALKEYCLI_AUTH", "REDISCLI_AUTH"} {
			v, ok := envByName(c)[name]
			if !ok || v.Value != "" || v.ValueFrom == nil || v.ValueFrom.SecretKeyRef == nil {
				t.Errorf("%s = %+v, want a secretKeyRef and no literal", name, v)
				continue
			}
			if ref := v.ValueFrom.SecretKeyRef; ref.Name != AuthSecretName("cache") || ref.Key != "password" {
				t.Errorf("%s refers to %s/%s, want %s/password", name, ref.Name, ref.Key, AuthSecretName("cache"))
			}
		}
	})
}

// fakeValkeyCLI answers INFO replication for the peers that have a file named after their host
// in FAKE_PEERS, and fails to connect to every other one. A file host.then replaces the answer
// after it was given once, which is how a peer changes role between two rounds. Every call is
// logged with whether a password arrived through the environment.
const fakeValkeyCLI = `#!/bin/sh
echo "$* auth=${VALKEYCLI_AUTH:+set}/${REDISCLI_AUTH:+set}" >>"$FAKE_CLI_LOG"
host=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-h" ]; then host="$2"; fi
  shift
done
if [ ! -f "$FAKE_PEERS/$host" ]; then
  echo "Could not connect to Valkey at $host" >&2
  exit 1
fi
cat "$FAKE_PEERS/$host"
if [ -f "$FAKE_PEERS/$host.then" ]; then
  mv "$FAKE_PEERS/$host.then" "$FAKE_PEERS/$host"
fi
`

// fakeValkeyServer records the file it was started with, that file's content and whether a
// password variable survived into its environment.
const fakeValkeyServer = `#!/bin/sh
{
  echo "file=$1"
  echo "auth=${VALKEYCLI_AUTH:-}${REDISCLI_AUTH:-}"
  cat "$1"
} >"$FAKE_SERVER_LOG"
`

const (
	startPod    = "cache-members-0"
	startDomain = "cache-headless.data.svc.cluster.local"
	startSelf   = startPod + "." + startDomain
	peerOne     = "cache-members-1." + startDomain
	peerTwo     = "cache-members-2." + startDomain
	peerThree   = "cache-members-3." + startDomain
	renderedCfg = "port 6379\nappendonly yes\n"
	password    = "start-member-canary"
)

// info builds an INFO replication reply with the CRLF line ends Valkey sends.
func info(lines ...string) string {
	return "# Replication\r\n" + strings.Join(lines, "\r\n") + "\r\n"
}

// The replies keep the field order of Valkey 9.0.0 INFO replication.
var (
	// A replica promoted while this member was away. It keeps the backlog it had as replica.
	promotedPrimary = info("role:master", "connected_slaves:0",
		"master_repl_offset:4800", "second_repl_offset:4711", "repl_backlog_active:1")
	// A primary that was never promoted and serves the replica that is still attached.
	livePrimary = info("role:master", "connected_slaves:1",
		"master_repl_offset:9100", "second_repl_offset:-1", "repl_backlog_active:1")
	// The same primary when this member was its only replica: no replica is connected, the
	// backlog stays.
	abandonedPrimary = info("role:master", "connected_slaves:0",
		"master_repl_offset:9100", "second_repl_offset:-1", "repl_backlog_active:1")
	// A member that restarted as primary. It writes without a backlog, so only its offset moves.
	restartedPrimary = info("role:master", "connected_slaves:0",
		"master_repl_offset:37", "second_repl_offset:-1", "repl_backlog_active:0")
	replicaOfSelf = info("role:slave", "master_host:"+startSelf, "master_port:6379",
		"master_link_status:down")
	replicaOfOther = info("role:slave", "master_host:"+peerOne, "master_port:6379",
		"master_link_status:up")
)

// startHarness runs start-member.sh in a temporary directory with fake valkey-cli and
// valkey-server first on the PATH. Nothing leaves the directory t.TempDir returns.
type startHarness struct {
	root  string
	peers string
	bin   string
	env   map[string]string
}

func newStartHarness(t *testing.T) *startHarness {
	t.Helper()

	root := t.TempDir()
	h := &startHarness{
		root:  root,
		peers: filepath.Join(root, "peers"),
		bin:   filepath.Join(root, "bin"),
	}
	for _, dir := range []string{h.peers, h.bin} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	writeExecutable(t, filepath.Join(h.bin, "valkey-cli"), fakeValkeyCLI)
	writeExecutable(t, filepath.Join(h.bin, "valkey-server"), fakeValkeyServer)

	source := filepath.Join(root, "valkey.conf")
	if err := os.WriteFile(source, []byte(renderedCfg), 0o600); err != nil {
		t.Fatalf("write the rendered configuration: %v", err)
	}

	h.env = map[string]string{
		"PATH":            h.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"POD_NAME":        startPod,
		"STATEFULSET":     "cache-members",
		"PEER_DOMAIN":     startDomain,
		"PORT":            "6379",
		"CONFIG_SOURCE":   source,
		"CONFIG_FILE":     filepath.Join(root, "tmp-valkey.conf"),
		"MAX_ORDINAL":     "16",
		"WAIT_SECONDS":    "30",
		"POLL_SECONDS":    "0",
		"ASK_SECONDS":     "5",
		"VALKEYCLI_AUTH":  password,
		"REDISCLI_AUTH":   password,
		"FAKE_PEERS":      h.peers,
		"FAKE_CLI_LOG":    filepath.Join(root, "cli.log"),
		"FAKE_SERVER_LOG": filepath.Join(root, "server.log"),
	}

	return h
}

// peer sets what a peer answers. then, when not empty, is its answer from the second call on.
func (h *startHarness) peer(t *testing.T, host, answer, then string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(h.peers, host), []byte(answer), 0o600); err != nil {
		t.Fatalf("write peer %s: %v", host, err)
	}
	if then == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(h.peers, host+".then"), []byte(then), 0o600); err != nil {
		t.Fatalf("write peer %s: %v", host, err)
	}
}

// run executes the embedded script, exactly as the container does, and returns what the fake
// server was started with.
func (h *startHarness) run(t *testing.T) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "sh", "-c", startMemberScript)
	for key, value := range h.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("start-member.sh exited %d: %s", exitErr.ExitCode(), out)
		}
		t.Fatalf("run start-member.sh: %v", err)
	}
	if strings.Contains(string(out), password) {
		t.Errorf("the output carries the password: %s", out)
	}

	return h.read(t, h.env["FAKE_SERVER_LOG"])
}

func (h *startHarness) read(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestStartMemberScript(t *testing.T) {
	follows := renderedCfg + "replicaof " + peerOne + " 6379\n"

	cases := []struct {
		name  string
		peers map[string][2]string
		wait  string
		want  string
	}{
		{name: "no peer answers", want: renderedCfg},
		{
			// A returning primary beside the replica the operator promoted.
			name:  "a returning primary follows the promoted peer",
			peers: map[string][2]string{peerOne: {promotedPrimary}, peerTwo: {replicaOfOther}},
			want:  follows,
		},
		{
			// The rollout restarts the replicas first. Starting as a primary here was the
			// split an operator upgrade caused.
			name:  "a restarted replica follows the live primary",
			peers: map[string][2]string{peerOne: {livePrimary}, peerTwo: {replicaOfOther}},
			want:  follows,
		},
		{
			name:  "a restarted only replica follows the primary that kept its backlog",
			peers: map[string][2]string{peerOne: {abandonedPrimary}},
			want:  follows,
		},
		{
			// It restarted as primary with the append only file and proves nothing. Following
			// it is how a full restart would lose the newer dataset.
			name:  "a restarted primary is not followed",
			peers: map[string][2]string{peerOne: {restartedPrimary}},
			want:  renderedCfg,
		},
		{
			name: "after a restart of every member nobody is followed",
			peers: map[string][2]string{
				peerOne: {restartedPrimary}, peerTwo: {restartedPrimary}, peerThree: {restartedPrimary},
			},
			want: renderedCfg,
		},
		{
			name:  "two promoted primaries are a split",
			peers: map[string][2]string{peerOne: {promotedPrimary}, peerTwo: {promotedPrimary}},
			want:  renderedCfg,
		},
		{
			name:  "a live and a promoted primary are a split",
			peers: map[string][2]string{peerOne: {livePrimary}, peerTwo: {promotedPrimary}},
			want:  renderedCfg,
		},
		{
			name:  "a replica that names this member is waited for until it is promoted",
			peers: map[string][2]string{peerOne: {replicaOfSelf, promotedPrimary}},
			want:  follows,
		},
		{
			name:  "the wait ends at its bound",
			peers: map[string][2]string{peerOne: {replicaOfSelf}},
			wait:  "0",
			want:  renderedCfg,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newStartHarness(t)
			for host, answers := range tc.peers {
				h.peer(t, host, answers[0], answers[1])
			}
			if tc.wait != "" {
				h.env["WAIT_SECONDS"] = tc.wait
			}

			server := h.run(t)

			want := "file=" + h.env["CONFIG_FILE"] + "\nauth=\n" + tc.want
			if server != want {
				t.Errorf("valkey-server saw\n%s\nwant\n%s", server, want)
			}
		})
	}
}

func TestStartMemberScriptAsksEveryPeerSafely(t *testing.T) {
	h := newStartHarness(t)
	h.env["TLS"] = "yes"
	h.env["TLS_CLIENT_CERT"] = "yes"
	h.env["TLS_DIR"] = "/etc/valkey-tls"
	h.env["PORT"] = "6380"
	h.run(t)

	calls := strings.Split(strings.TrimSpace(h.read(t, h.env["FAKE_CLI_LOG"])), "\n")
	// Ordinals 0 to 16 without its own.
	if len(calls) != 16 {
		t.Fatalf("got %d calls, want 16 peers asked:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	for _, call := range calls {
		if strings.Contains(call, password) {
			t.Errorf("the password is on the command line: %s", call)
		}
		if strings.Contains(call, startSelf) {
			t.Errorf("the member asked itself: %s", call)
		}
		for _, want := range []string{
			"-p 6380", "--tls --cacert /etc/valkey-tls/ca.crt",
			"--cert /etc/valkey-tls/tls.crt --key /etc/valkey-tls/tls.key",
			"INFO replication", "auth=set/set",
		} {
			if !strings.Contains(call, want) {
				t.Errorf("call %q lacks %q", call, want)
			}
		}
	}
}
