// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func sentinelTestInstance(tlsEnabled bool) instance {
	owner := &valkeyv1alpha1.ValkeySentinel{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data", UID: "owner-uid"},
	}
	spec := valkeyv1alpha1.ValkeyCommonSpec{Version: "9.1"}
	spec.TLS.Enabled = tlsEnabled
	return newInstance(owner, valkey.TopologySentinel, spec, 3)
}

// sentinelCount is the number of sentinels the tests run, with a quorum of two.
const (
	sentinelCount  = int32(3)
	sentinelQuorum = int32(2)
)

// setSentinels registers every sentinel with the same view of the primary.
func setSentinels(cluster *fakeCluster, view valkey.SentinelPrimary) {
	for ordinal := range sentinelCount {
		cluster.set(valkey.PodName("cache-sentinel", ordinal), &fakeMember{SentinelView: view})
	}
}

// eachSentinel changes every registered sentinel.
func eachSentinel(cluster *fakeCluster, change func(*fakeMember)) {
	for ordinal := range sentinelCount {
		change(cluster.members[valkey.PodName("cache-sentinel", ordinal)])
	}
}

func TestValidateSentinelSpec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		members  int32
		sentinel valkeyv1alpha1.SentinelSpec
		wantErr  bool
	}{
		{"three sentinels, quorum two", 3, valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2}, false},
		{"one sentinel, quorum one", 2, valkeyv1alpha1.SentinelSpec{Replicas: 1, Quorum: 1}, false},
		{"quorum above the sentinel count", 3, valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 4}, true},
		{"quorum not a majority", 3, valkeyv1alpha1.SentinelSpec{Replicas: 4, Quorum: 2}, true},
		{"quorum zero", 3, valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 0}, true},
		{"one member has nothing to promote", 1, valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateSentinelSpec(valkeyv1alpha1.ValkeySentinelSpec{
				Replicas: tt.members, Sentinel: tt.sentinel,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, errInvalidSpec) {
				t.Errorf("err = %v, want errInvalidSpec", err)
			}
		})
	}
}

func TestQuorumReachable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		ready, quorum int32
		want          bool
	}{
		{3, 2, true},
		{2, 2, true},
		{1, 2, false},
		{0, 2, false},
		// An unset quorum is never reachable rather than always.
		{3, 0, false},
	}
	for _, tt := range tests {
		if got := quorumReachable(tt.ready, tt.quorum); got != tt.want {
			t.Errorf("quorumReachable(%d, %d) = %v, want %v", tt.ready, tt.quorum, got, tt.want)
		}
	}
}

func TestSentinelNamesPod(t *testing.T) {
	t.Parallel()

	fqdn := valkey.PodFQDN("cache-1", "cache-headless", "data")

	tests := []struct {
		name string
		host string
		ip   string
		want bool
	}{
		{"by pod dns name", fqdn, "", true},
		{"by pod ip", "10.0.0.7", "10.0.0.7", true},
		{"another pod", valkey.PodFQDN("cache-2", "cache-headless", "data"), "10.0.0.7", false},
		{"another ip", "10.0.0.8", "10.0.0.7", false},
		{"no ip known never matches an ip", "10.0.0.7", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			view := valkey.SentinelPrimary{Host: tt.host}
			if got := sentinelNamesPod(view, "cache-1", tt.ip); got != tt.want {
				t.Errorf("sentinelNamesPod = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRenderSentinelConfigKeepsThePasswordOutOfTheTrigger(t *testing.T) {
	t.Parallel()

	in := sentinelTestInstance(false)
	spec := valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2, DownAfterMilliseconds: 5000}

	first, firstHash := renderSentinelConfig(in, spec, credentials{Password: "one", SecretName: "s", Version: "1"})
	second, secondHash := renderSentinelConfig(in, spec, credentials{Password: "two", SecretName: "s", Version: "1"})
	_, bumpedHash := renderSentinelConfig(in, spec, credentials{Password: "two", SecretName: "s", Version: "2"})

	if !strings.Contains(first, "auth-pass cache one") || !strings.Contains(second, "auth-pass cache two") {
		t.Fatalf("the rendered configuration lacks the password:\n%s", first)
	}
	if firstHash != secondHash {
		t.Error("the trigger changed with the password value alone")
	}
	if firstHash == bumpedHash {
		t.Error("the trigger did not change with the Secret version")
	}
	if strings.Contains(firstHash, "one") {
		t.Error("the trigger carries the password")
	}
}

func TestRenderSentinelConfigStartsFromPodZero(t *testing.T) {
	t.Parallel()

	// A stable starting point: the current primary would change the file on every failover.
	rendered, _ := renderSentinelConfig(sentinelTestInstance(true),
		valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2}, credentials{})

	want := "sentinel monitor cache cache-0.cache-headless.data.svc.cluster.local 6380 2"
	if !strings.Contains(rendered, want) {
		t.Errorf("configuration lacks %q:\n%s", want, rendered)
	}
}

// recordingDialer wraps a fake cluster and remembers every address it was asked for.
type recordingDialer struct {
	inner dialer
	opts  []dialOptions
}

func (r *recordingDialer) dial(opts dialOptions) (admin, error) {
	r.opts = append(r.opts, opts)
	return r.inner(opts)
}

func TestSentinelFailoverAsksTheSentinelsForTheMemberThatIsPrimary(t *testing.T) {
	t.Parallel()

	in := sentinelTestInstance(false)
	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")

	cluster := newFakeCluster()
	setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master"})

	c := fake.NewClientBuilder().WithScheme(authScheme(t)).Build()
	failover := sentinelFailover(c, cluster.dialer(), in, credentials{}, sentinelQuorum, sentinelCount, true)
	if err := failover(context.Background(), "cache-0"); err != nil {
		t.Fatalf("sentinelFailover: %v", err)
	}

	// One sentinel, asked once: the check and the command share a connection.
	if got := strings.Join(cluster.SentinelFailovers, ","); got != "cache-sentinel-0:cache" {
		t.Errorf("sentinel failovers = %q, want one on the first sentinel for group cache", got)
	}
	if len(cluster.FailedOver) != 0 {
		t.Errorf("a handover ran on the member itself: %v", cluster.FailedOver)
	}
}

func TestSentinelFailoverRefusesWhatItCannotDoSafely(t *testing.T) {
	t.Parallel()

	cache1 := valkey.PodFQDN("cache-1", "cache-headless", "data")

	tests := []struct {
		name     string
		quorumUp bool
		view     valkey.SentinelPrimary
	}{
		{"fewer sentinels than the quorum", false, valkey.SentinelPrimary{Host: valkey.PodFQDN("cache-0", "cache-headless", "data")}},
		{"sentinels watch another member", true, valkey.SentinelPrimary{Host: cache1, Port: 6379}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := newFakeCluster()
			setSentinels(cluster, tt.view)

			c := fake.NewClientBuilder().WithScheme(authScheme(t)).Build()
			err := sentinelFailover(c, cluster.dialer(), sentinelTestInstance(false), credentials{},
				sentinelQuorum, sentinelCount, tt.quorumUp)(context.Background(), "cache-0")
			if !errors.Is(err, errSentinelDisagrees) {
				t.Fatalf("err = %v, want errSentinelDisagrees", err)
			}
			if len(cluster.SentinelFailovers) != 0 {
				t.Errorf("sentinels were asked anyway: %v", cluster.SentinelFailovers)
			}
		})
	}
}

func TestSentinelFailoverTreatsAFailoverInProgressAsDone(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cluster := newFakeCluster()
	setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379})
	eachSentinel(cluster, func(m *fakeMember) {
		m.SentinelFailoverError = errors.New("INPROG Failover already in progress")
	})

	c := fake.NewClientBuilder().WithScheme(authScheme(t)).Build()
	failover := sentinelFailover(c, cluster.dialer(), sentinelTestInstance(false), credentials{},
		sentinelQuorum, sentinelCount, true)
	if err := failover(context.Background(), "cache-0"); err != nil {
		t.Errorf("err = %v, want nil while a failover runs", err)
	}

	eachSentinel(cluster, func(m *fakeMember) {
		m.SentinelFailoverError = errors.New("NOGOODSLAVE No suitable replica to promote")
	})
	if err := failover(context.Background(), "cache-0"); err == nil {
		t.Error("err = nil, want the refusal to be reported")
	}
}

func TestSentinelsAreDialledWithTheInstanceTLSAndNoPassword(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cluster := newFakeCluster()
	setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6380})

	recorder := &recordingDialer{inner: cluster.dialer()}
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	creds := credentials{Password: "members-only", TLS: conf}

	in := sentinelTestInstance(true)
	if got := len(askSentinels(context.Background(), recorder.dial, in, creds, sentinelCount).Views); got != 3 {
		t.Fatalf("answers = %d, want one per sentinel", got)
	}
	c := fake.NewClientBuilder().WithScheme(authScheme(t)).Build()
	failover := sentinelFailover(c, recorder.dial, in, creds, sentinelQuorum, sentinelCount, true)
	if err := failover(context.Background(), "cache-0"); err != nil {
		t.Fatalf("sentinelFailover: %v", err)
	}

	if len(recorder.opts) < 3 {
		t.Fatalf("dials = %d, want at least 3", len(recorder.opts))
	}
	for _, opts := range recorder.opts {
		if opts.TLS != conf {
			t.Errorf("dial to %s did not use the instance TLS settings", opts.Host)
		}
		if opts.Port != valkey.PortSentinelTLS {
			t.Errorf("dial to %s on port %d, want the sentinel TLS port", opts.Host, opts.Port)
		}
		if opts.Password != "" {
			t.Errorf("dial to %s carried the member password", opts.Host)
		}
	}
}

func TestSentinelFailoverChecksAndCommandsOnOneConnection(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cluster := newFakeCluster()
	setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master"})

	recorder := &recordingDialer{inner: cluster.dialer()}
	c := fake.NewClientBuilder().WithScheme(authScheme(t)).Build()
	failover := sentinelFailover(c, recorder.dial, sentinelTestInstance(false), credentials{},
		sentinelQuorum, sentinelCount, true)
	if err := failover(context.Background(), "cache-0"); err != nil {
		t.Fatalf("sentinelFailover: %v", err)
	}

	// One dial per sentinel to read the set, then a single one that is checked and commanded.
	if want := int(sentinelCount) + 1; len(recorder.opts) != want {
		t.Errorf("dials = %d, want %d", len(recorder.opts), want)
	}
}

func TestSentinelViews(t *testing.T) {
	t.Parallel()

	cache0 := valkey.SentinelPrimary{Host: "cache-0.cache-headless.data.svc.cluster.local", Port: 6379, Flags: "master"}
	cache1 := valkey.SentinelPrimary{Host: "cache-1.cache-headless.data.svc.cluster.local", Port: 6379, Flags: "master"}
	failing := cache0
	failing.Flags = "master,failover_in_progress"

	tests := []struct {
		name      string
		views     []valkey.SentinelPrimary
		unanimous bool
		address   string
	}{
		{"all agree", []valkey.SentinelPrimary{cache0, cache0, cache0}, true, "cache-0.cache-headless.data.svc.cluster.local:6379"},
		{"a quorum agrees", []valkey.SentinelPrimary{cache0, cache0}, true, "cache-0.cache-headless.data.svc.cluster.local:6379"},
		{"fewer than a quorum answer", []valkey.SentinelPrimary{cache0}, false, "cache-0.cache-headless.data.svc.cluster.local:6379"},
		{"one sentinel differs", []valkey.SentinelPrimary{cache0, cache1, cache0}, false, ""},
		{"one sentinel is mid failover", []valkey.SentinelPrimary{cache0, failing, cache0}, false, "cache-0.cache-headless.data.svc.cluster.local:6379"},
		{"none answers", nil, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			views := sentinelViews{Views: tt.views}
			if got := views.Unanimous(sentinelQuorum); got != tt.unanimous {
				t.Errorf("Unanimous = %v, want %v", got, tt.unanimous)
			}
			if got := views.Address(); got != tt.address {
				t.Errorf("Address = %q, want %q", got, tt.address)
			}
		})
	}
}
