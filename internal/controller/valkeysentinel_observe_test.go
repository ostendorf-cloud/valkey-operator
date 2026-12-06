// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var failoverMoment = metav1.NewTime(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

// sentinelFixture is a sentinel instance named cache in data: three members, three sentinels with a
// quorum of two, a ready StatefulSet for each and one pod per member, backed by a fake API client.
type sentinelFixture struct {
	reconciler *ValkeySentinelReconciler
	instance   *valkeyv1alpha1.ValkeySentinel
	status     *valkeyv1alpha1.ValkeySentinelStatus
	// blocked is what the last observe reported as holding the instance back, empty when whole.
	blocked string
}

type sentinelFixtureOptions struct {
	// ReadySentinels defaults to three.
	ReadySentinels *int32
	// Previous is what the last pass left in status.primary.
	Previous string
	// Outdated names the pods that run the previous revision.
	Outdated map[string]bool
	// ReadyMembers defaults to all of them.
	ReadyMembers *int32
}

func int32Ptr(v int32) *int32 { return &v }

func newSentinelFixture(t *testing.T, cluster *fakeCluster, opts sentinelFixtureOptions) *sentinelFixture {
	t.Helper()

	const members = int32(3)

	instance := &valkeyv1alpha1.ValkeySentinel{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data", UID: "owner-uid", Generation: 1},
		Spec: valkeyv1alpha1.ValkeySentinelSpec{
			Replicas: members,
			Sentinel: valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2},
		},
	}

	readyMembers := members
	if opts.ReadyMembers != nil {
		readyMembers = *opts.ReadyMembers
	}
	readySentinels := int32(3)
	if opts.ReadySentinels != nil {
		readySentinels = *opts.ReadySentinels
	}

	memberSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: valkey.MembersName("cache"), Namespace: "data"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: int32Ptr(members),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "valkey"}},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas: members, ReadyReplicas: readyMembers, UpdateRevision: "rev2",
		},
	}
	sentinelSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: valkey.SentinelName("cache"), Namespace: "data"},
		Spec:       appsv1.StatefulSetSpec{Replicas: int32Ptr(3)},
		Status:     appsv1.StatefulSetStatus{Replicas: 3, ReadyReplicas: readySentinels},
	}

	objects := []client.Object{instance, memberSet, sentinelSet}
	for ordinal := range members {
		revision := "rev2"
		name := valkey.PodName(valkey.MembersName("cache"), ordinal)
		if opts.Outdated[name] {
			revision = "rev1"
		}
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "data",
			Labels:    map[string]string{"app": "valkey", revisionLabel: revision},
		}})
	}

	scheme := authScheme(t)
	return &sentinelFixture{
		reconciler: &ValkeySentinelReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
			Scheme: scheme,
			Dialer: cluster.dialer(),
			now:    func() metav1.Time { return failoverMoment },
		},
		instance: instance,
		status:   &valkeyv1alpha1.ValkeySentinelStatus{ValkeyCommonStatus: valkeyv1alpha1.ValkeyCommonStatus{}, Primary: opts.Previous},
	}
}

func (f *sentinelFixture) observe(t *testing.T) (bool, error) {
	t.Helper()

	in := newInstance(f.instance, valkey.TopologySentinel, f.instance.Spec.ValkeyCommonSpec, f.instance.Spec.Replicas)
	blocked, err := f.reconciler.observeTopology(context.Background(), f.instance, f.status, credentials{}, in)
	f.blocked = blocked
	return blocked == "", err
}

func (f *sentinelFixture) roleOf(t *testing.T, ordinal string) (string, bool) {
	t.Helper()

	var pod corev1.Pod
	key := client.ObjectKey{Namespace: "data", Name: "cache-" + ordinal}
	if err := f.reconciler.Get(context.Background(), key, &pod); err != nil {
		t.Fatalf("read pod %s: %v", key.Name, err)
	}
	role, ok := pod.Labels[valkey.LabelRole]
	return role, ok
}

func (f *sentinelFixture) podExists(t *testing.T, name string) bool {
	t.Helper()

	var pod corev1.Pod
	err := f.reconciler.Get(context.Background(), client.ObjectKey{Namespace: "data", Name: name}, &pod)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatalf("read pod %s: %v", name, err)
	}
	return true
}

// formed is a healthy three member instance whose primary is cache-<primary>.
func formed(primaryOrdinal int) (*fakeCluster, string) {
	headless := "cache-headless"
	names := []string{"cache-0", "cache-1", "cache-2"}
	primaryFQDN := valkey.PodFQDN(names[primaryOrdinal], headless, "data")

	cluster := newFakeCluster()
	for ordinal, name := range names {
		if ordinal == primaryOrdinal {
			cluster.set(name, withReplicas(withData(primary(100, "9.1.0"), 5), 2))
			continue
		}
		cluster.set(name, replica(primaryFQDN, 100, true, "9.1.0"))
	}
	setSentinels(cluster, valkey.SentinelPrimary{Host: primaryFQDN, Port: 6379, Flags: "master"})
	return cluster, primaryFQDN
}

func TestObserveTopologyPublishesWhatTheMembersAndSentinelsReport(t *testing.T) {
	t.Parallel()

	cluster, primaryFQDN := formed(0)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if !ready {
		t.Error("ready = false, want true for a whole instance")
	}

	status := fixture.status
	if status.Primary != "cache-0" {
		t.Errorf("primary = %q, want cache-0", status.Primary)
	}
	if status.SentinelPrimaryAddress != primaryFQDN+":6379" {
		t.Errorf("sentinelPrimaryAddress = %q, want %q", status.SentinelPrimaryAddress, primaryFQDN+":6379")
	}
	if status.ReadyReplicas != 2 {
		t.Errorf("readyReplicas = %d, want 2", status.ReadyReplicas)
	}
	if status.ReadySentinels != 3 || !status.QuorumReachable {
		t.Errorf("readySentinels = %d, quorumReachable = %v, want 3 and true",
			status.ReadySentinels, status.QuorumReachable)
	}
	if status.LastFailoverTime != nil {
		t.Errorf("lastFailoverTime = %v, want none before any failover", status.LastFailoverTime)
	}

	if role, _ := fixture.roleOf(t, "0"); role != string(valkey.RolePrimary) {
		t.Errorf("cache-0 role = %q, want primary", role)
	}
	if role, _ := fixture.roleOf(t, "1"); role != string(valkey.RoleReplica) {
		t.Errorf("cache-1 role = %q, want replica", role)
	}
}

func TestObserveTopologyDoesNotRepointAFormedInstance(t *testing.T) {
	t.Parallel()

	// After a failover the members follow whoever the sentinels promoted. Pointing them anywhere
	// else would fight the component that owns the topology.
	cluster, _ := formed(1)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-1"})

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if len(cluster.Followed)+len(cluster.Promoted) != 0 {
		t.Errorf("the reconciler changed the topology: followed %v, promoted %v",
			cluster.Followed, cluster.Promoted)
	}
}

func TestObserveTopologyTimestampsAFailover(t *testing.T) {
	t.Parallel()

	cluster, _ := formed(1)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}

	if fixture.status.Primary != "cache-1" {
		t.Errorf("primary = %q, want cache-1", fixture.status.Primary)
	}
	if got := fixture.status.LastFailoverTime; got == nil || !got.Equal(&failoverMoment) {
		t.Errorf("lastFailoverTime = %v, want %v", got, failoverMoment)
	}
}

func TestObserveTopologyKeepsTheTimestampWhileThePrimaryStaysPut(t *testing.T) {
	t.Parallel()

	earlier := metav1.NewTime(failoverMoment.Add(-time.Hour))
	cluster, _ := formed(0)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})
	fixture.status.LastFailoverTime = &earlier

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if got := fixture.status.LastFailoverTime; got == nil || !got.Equal(&earlier) {
		t.Errorf("lastFailoverTime = %v, want the earlier %v", got, earlier)
	}
}

func TestObserveTopologyWaitsForTheSentinelsWhenNoMemberIsPrimary(t *testing.T) {
	t.Parallel()

	// The primary was lost and every survivor is a replica. Promoting one here would race the
	// sentinels, which own that decision.
	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cluster := newFakeCluster()
	cluster.set("cache-0", &fakeMember{DialError: errUnreachableForTest})
	cluster.set("cache-1", replica(cache0, 100, false, "9.1.0"))
	cluster.set("cache-2", replica(cache0, 99, false, "9.1.0"))
	setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master,s_down"})

	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true, want false without a primary")
	}
	if len(cluster.Promoted)+len(cluster.Followed)+len(cluster.SentinelFailovers) != 0 {
		t.Errorf("the reconciler acted: promoted %v, followed %v, sentinel failovers %v",
			cluster.Promoted, cluster.Followed, cluster.SentinelFailovers)
	}
	// Kept, so the pass that sees the new primary can tell that the role moved.
	if fixture.status.Primary != "cache-0" {
		t.Errorf("primary = %q, want the last confirmed one kept", fixture.status.Primary)
	}
}

func TestObserveTopologyBootstrapsAnUnformedSet(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()
	for _, name := range []string{"cache-0", "cache-1", "cache-2"} {
		cluster.set(name, primary(0, "9.1.0"))
	}
	setSentinels(cluster, valkey.SentinelPrimary{
		Host: valkey.PodFQDN("cache-0", "cache-headless", "data"), Port: 6379, Flags: "master",
	})

	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true, want false until the members confirm the topology")
	}

	want := map[string]bool{"cache-1->cache-0": true, "cache-2->cache-0": true}
	for _, followed := range cluster.Followed {
		delete(want, followed)
	}
	if len(want) != 0 || len(cluster.Followed) != 2 {
		t.Errorf("followed = %v, want cache-1 and cache-2 pointed at cache-0", cluster.Followed)
	}
}

func TestObserveTopologyReportsASplitAndTakesTheLabelOff(t *testing.T) {
	t.Parallel()

	// Two members hold data and claim the role, and the sentinels name neither of them.
	cluster := newFakeCluster()
	cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
	cluster.set("cache-1", withData(primary(90, "9.1.0"), 7))
	cluster.set("cache-2", &fakeMember{DialError: errUnreachableForTest})
	setSentinels(cluster, valkey.SentinelPrimary{
		Host: valkey.PodFQDN("cache-2", "cache-headless", "data"), Port: 6379, Flags: "master",
	})

	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

	_, err := fixture.observe(t)
	if !errors.Is(err, errSplit) {
		t.Fatalf("err = %v, want errSplit", err)
	}
	if fixture.status.Primary != "" {
		t.Errorf("primary = %q, want none while no member is confirmed", fixture.status.Primary)
	}
	if len(cluster.Followed)+len(cluster.Promoted) != 0 {
		t.Errorf("a split was reconciled: followed %v, promoted %v", cluster.Followed, cluster.Promoted)
	}
}

func TestObserveTopologyIsNotWholeWithoutAQuorum(t *testing.T) {
	t.Parallel()

	cluster, _ := formed(0)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{ReadySentinels: int32Ptr(1)})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true with one sentinel of a quorum of two")
	}
	if fixture.status.QuorumReachable || fixture.status.ReadySentinels != 1 {
		t.Errorf("readySentinels = %d, quorumReachable = %v, want 1 and false",
			fixture.status.ReadySentinels, fixture.status.QuorumReachable)
	}
}

func TestObserveTopologyIsNotWholeWhenSentinelsWatchAnotherMember(t *testing.T) {
	t.Parallel()

	cluster, _ := formed(0)
	eachSentinel(cluster, func(m *fakeMember) {
		m.SentinelView.Host = valkey.PodFQDN("cache-2", "cache-headless", "data")
	})
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true while sentinels and members disagree")
	}
	// Both are published, so the disagreement is visible.
	if fixture.status.Primary != "cache-0" ||
		fixture.status.SentinelPrimaryAddress != valkey.PodFQDN("cache-2", "cache-headless", "data")+":6379" {
		t.Errorf("primary %q, sentinel address %q", fixture.status.Primary, fixture.status.SentinelPrimaryAddress)
	}
}

func TestObserveTopologyReportsNoSentinelAddressWhenNoneAnswers(t *testing.T) {
	t.Parallel()

	cluster, _ := formed(0)
	eachSentinel(cluster, func(m *fakeMember) { m.DialError = errUnreachableForTest })
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true with no sentinel answering")
	}
	if fixture.status.SentinelPrimaryAddress != "" {
		t.Errorf("sentinelPrimaryAddress = %q, want none", fixture.status.SentinelPrimaryAddress)
	}
}

func TestObserveTopologyFailsOverThroughTheSentinelsBeforeDeletingThePrimary(t *testing.T) {
	t.Parallel()

	// Every replica is current and the primary is not.
	cluster, _ := formed(0)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{
		Previous: "cache-0",
		Outdated: map[string]bool{"cache-0": true},
	})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready {
		t.Error("ready = true while the primary still runs the previous revision")
	}

	if len(cluster.SentinelFailovers) != 1 || cluster.SentinelFailovers[0] != "cache-sentinel-0:cache" {
		t.Errorf("sentinel failovers = %v, want one for group cache", cluster.SentinelFailovers)
	}
	if len(cluster.FailedOver) != 0 {
		t.Errorf("the handover ran on the member itself: %v", cluster.FailedOver)
	}
	if !fixture.podExists(t, "cache-0") {
		t.Error("the primary pod was deleted in the same pass as the failover request")
	}
}

func TestObserveTopologyRestartsTheOldPrimaryOnceTheRoleMoved(t *testing.T) {
	t.Parallel()

	// The sentinels promoted cache-1. cache-0 is a replica on the previous revision now.
	cluster, _ := formed(1)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{
		Previous: "cache-1",
		Outdated: map[string]bool{"cache-0": true},
	})

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}
	if fixture.podExists(t, "cache-0") {
		t.Error("the old primary was not restarted after the role moved")
	}
	if len(cluster.SentinelFailovers) != 0 {
		t.Errorf("another failover was requested: %v", cluster.SentinelFailovers)
	}
}

func TestObserveTopologyRefusesToHandOverWithoutAQuorum(t *testing.T) {
	t.Parallel()

	cluster, _ := formed(0)
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{
		ReadySentinels: int32Ptr(1),
		Outdated:       map[string]bool{"cache-0": true},
	})

	_, err := fixture.observe(t)
	if !errors.Is(err, errSentinelDisagrees) {
		t.Fatalf("err = %v, want errSentinelDisagrees", err)
	}
	if len(cluster.SentinelFailovers) != 0 {
		t.Errorf("sentinels were asked without a quorum: %v", cluster.SentinelFailovers)
	}
	if !fixture.podExists(t, "cache-0") {
		t.Error("the primary pod was deleted")
	}
}

// promotedDuringFailover is a formed instance in the middle of a failover. The sentinels promoted
// cache-1, which holds nothing of its own yet and so looks like an unattached member. cache-0 is
// the old primary, still claiming the role with its data and its replica attached, and cache-2
// still follows it.
func promotedDuringFailover() *fakeCluster {
	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")

	cluster := newFakeCluster()
	cluster.set("cache-0", withReplicas(withData(primary(100, "9.1.0"), 5), 1))
	cluster.set("cache-1", primary(100, "9.1.0"))
	cluster.set("cache-2", replica(cache0, 100, true, "9.1.0"))
	return cluster
}

func TestObserveTopologyLeavesAFailoverInFlightAlone(t *testing.T) {
	t.Parallel()

	cache1 := valkey.PodFQDN("cache-1", "cache-headless", "data")
	tests := []struct {
		name  string
		views []valkey.SentinelPrimary
	}{
		{"a sentinel reports the failover in progress", []valkey.SentinelPrimary{
			{Host: cache1, Port: 6379, Flags: "master,failover_in_progress"},
			{Host: cache1, Port: 6379, Flags: "master"},
			{Host: cache1, Port: 6379, Flags: "master"},
		}},
		{"the sentinels name different members", []valkey.SentinelPrimary{
			{Host: cache1, Port: 6379, Flags: "master"},
			{Host: valkey.PodFQDN("cache-0", "cache-headless", "data"), Port: 6379, Flags: "master"},
			{Host: cache1, Port: 6379, Flags: "master"},
		}},
		{"no sentinel answers", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := promotedDuringFailover()
			for ordinal, view := range tt.views {
				cluster.set(valkey.PodName("cache-sentinel", int32(ordinal)), &fakeMember{SentinelView: view})
			}
			fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

			ready, err := fixture.observe(t)
			if err != nil {
				t.Fatalf("observe: %v", err)
			}
			if ready {
				t.Error("ready = true in the middle of a failover")
			}
			// The old behaviour pointed the empty promoted member back at the old primary.
			if len(cluster.Followed)+len(cluster.Promoted)+len(cluster.SentinelFailovers) != 0 {
				t.Errorf("the reconciler acted: followed %v, promoted %v", cluster.Followed, cluster.Promoted)
			}
		})
	}
}

// The sentinel that runs a failover is the only one that reports it. With that one unreachable the
// others still name the old primary and look settled, so the empty promoted member must not be
// pointed back at it.
func TestObserveTopologyDoesNotUndoAFailoverWhenTheLeaderSentinelIsUnreachable(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	tests := []struct {
		name   string
		mutate func(*fakeMember)
	}{
		{"the connection fails", func(m *fakeMember) { m.DialError = errors.New("connection refused") }},
		{"the command fails", func(m *fakeMember) { m.SentinelError = errors.New("timeout") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := promotedDuringFailover()
			setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master"})
			tt.mutate(cluster.members["cache-sentinel-0"])
			fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

			if _, err := fixture.observe(t); err != nil {
				t.Fatalf("observe: %v", err)
			}
			if len(cluster.Followed)+len(cluster.Promoted) != 0 {
				t.Errorf("the reconciler acted: followed %v, promoted %v", cluster.Followed, cluster.Promoted)
			}
		})
	}
}

func TestObserveTopologyFollowsTheSentinelsOnceTheyAgree(t *testing.T) {
	t.Parallel()

	cluster := promotedDuringFailover()
	setSentinels(cluster, valkey.SentinelPrimary{
		Host: valkey.PodFQDN("cache-1", "cache-headless", "data"), Port: 6379, Flags: "master",
	})
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{Previous: "cache-0"})

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}

	// The replica follows the member the sentinels chose. The old primary holds data, so it is
	// left for the sentinels to demote, and the promoted member is never pointed anywhere.
	if got := cluster.Followed; len(got) != 1 || got[0] != "cache-2->cache-1" {
		t.Errorf("followed = %v, want only cache-2 pointed at cache-1", got)
	}
}

func TestObserveTopologyShowsNothingBeforeAMemberIsUp(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()
	fixture := newSentinelFixture(t, cluster, sentinelFixtureOptions{
		ReadyMembers: int32Ptr(0), ReadySentinels: int32Ptr(0), Previous: "cache-0",
	})

	ready, err := fixture.observe(t)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if ready || fixture.status.Primary != "" || fixture.status.ReadySentinels != 0 || fixture.status.QuorumReachable {
		t.Errorf("ready %v, status %+v, want an empty report", ready, fixture.status)
	}
}

func TestObserveTopologyNamesTheCheckThatHoldsItBack(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cache1 := valkey.PodFQDN("cache-1", "cache-headless", "data")
	cache2 := valkey.PodFQDN("cache-2", "cache-headless", "data")

	tests := []struct {
		name  string
		setup func() (*fakeCluster, sentinelFixtureOptions)
		prep  func(*testing.T, *sentinelFixture)
		want  string
	}{
		{
			name: "whole instance",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				return cluster, sentinelFixtureOptions{}
			},
			want: "",
		},
		{
			name: "member StatefulSet missing",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				return newFakeCluster(), sentinelFixtureOptions{}
			},
			prep: func(t *testing.T, f *sentinelFixture) {
				set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: valkey.MembersName("cache"), Namespace: "data"}}
				if err := f.reconciler.Delete(context.Background(), set); err != nil {
					t.Fatalf("delete statefulset: %v", err)
				}
			},
			want: "StatefulSet does not exist",
		},
		{
			name: "no member pod ready",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				return newFakeCluster(), sentinelFixtureOptions{ReadyMembers: int32Ptr(0)}
			},
			want: "no member pod is ready",
		},
		{
			name: "members not formed yet",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster := newFakeCluster()
				for _, name := range []string{"cache-0", "cache-1", "cache-2"} {
					cluster.set(name, primary(0, "9.1.0"))
				}
				setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master"})
				return cluster, sentinelFixtureOptions{}
			},
			want: "being formed",
		},
		{
			name: "no member is primary",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster := newFakeCluster()
				cluster.set("cache-0", &fakeMember{DialError: errUnreachableForTest})
				cluster.set("cache-1", replica(cache0, 100, false, "9.1.0"))
				cluster.set("cache-2", replica(cache0, 99, false, "9.1.0"))
				setSentinels(cluster, valkey.SentinelPrimary{Host: cache0, Port: 6379, Flags: "master,s_down"})
				return cluster, sentinelFixtureOptions{Previous: "cache-0"}
			},
			want: "no member reports the primary role",
		},
		{
			name: "member unreachable",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				cluster.set("cache-2", &fakeMember{DialError: errUnreachableForTest})
				return cluster, sentinelFixtureOptions{}
			},
			want: "[cache-2] did not answer",
		},
		{
			name: "StatefulSet ready replicas below spec",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				return cluster, sentinelFixtureOptions{ReadyMembers: int32Ptr(2)}
			},
			want: "StatefulSet reports 2 of 3 pods ready",
		},
		{
			name: "replica not in sync",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				cluster.set("cache-2", replica(cache0, 100, false, "9.1.0"))
				return cluster, sentinelFixtureOptions{}
			},
			want: "1 of 2 replicas are in sync",
		},
		{
			name: "sentinel quorum not reachable",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				return cluster, sentinelFixtureOptions{ReadySentinels: int32Ptr(1)}
			},
			want: "1 sentinels are ready, a quorum needs 2",
		},
		{
			name: "sentinels name another member",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				eachSentinel(cluster, func(m *fakeMember) { m.SentinelView.Host = cache2 })
				return cluster, sentinelFixtureOptions{}
			},
			want: "sentinels say " + cache2 + ":6379 flags \"master\"",
		},
		{
			name: "no sentinel answers",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				eachSentinel(cluster, func(m *fakeMember) { m.DialError = errUnreachableForTest })
				return cluster, sentinelFixtureOptions{}
			},
			want: "none of 3 sentinels answered",
		},
		{
			name: "rollout in progress",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster, _ := formed(0)
				return cluster, sentinelFixtureOptions{Outdated: map[string]bool{"cache-1": true}}
			},
			want: "rollout to the current revision is in progress",
		},
		{
			name: "split with sentinels unsettled",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster := promotedDuringFailover()
				setSentinels(cluster, valkey.SentinelPrimary{Host: cache1, Port: 6379, Flags: "master,failover_in_progress"})
				return cluster, sentinelFixtureOptions{Previous: "cache-0"}
			},
			want: "sentinels are not settled",
		},
		{
			name: "split with a sentinel silent",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster := promotedDuringFailover()
				setSentinels(cluster, valkey.SentinelPrimary{Host: cache1, Port: 6379, Flags: "master"})
				cluster.members["cache-sentinel-0"].DialError = errUnreachableForTest
				return cluster, sentinelFixtureOptions{Previous: "cache-0"}
			},
			want: "only 2 of 3 sentinels answered",
		},
		{
			name: "split followed to the sentinels choice",
			setup: func() (*fakeCluster, sentinelFixtureOptions) {
				cluster := promotedDuringFailover()
				setSentinels(cluster, valkey.SentinelPrimary{Host: cache1, Port: 6379, Flags: "master"})
				return cluster, sentinelFixtureOptions{Previous: "cache-0"}
			},
			want: "repointing the others at cache-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster, opts := tt.setup()
			fixture := newSentinelFixture(t, cluster, opts)
			if tt.prep != nil {
				tt.prep(t, fixture)
			}

			ready, err := fixture.observe(t)
			if err != nil {
				t.Fatalf("observe: %v", err)
			}
			if tt.want == "" {
				if !ready || fixture.blocked != "" {
					t.Errorf("ready %v, blocked %q, want a whole instance", ready, fixture.blocked)
				}
				return
			}
			if ready || !strings.Contains(fixture.blocked, tt.want) {
				t.Errorf("ready %v, blocked %q, want it to contain %q", ready, fixture.blocked, tt.want)
			}
		})
	}
}
