// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strconv"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// observeFixture is a standalone instance named cache in data, with a ready StatefulSet and one
// pod per member, backed by a fake API client. The members answer through the fake cluster.
type observeFixture struct {
	reconciler *ValkeyStandaloneReconciler
	instance   *valkeyv1alpha1.ValkeyStandalone
	status     *valkeyv1alpha1.ValkeyStandaloneStatus
}

// newObserveFixture builds the fixture. podRoles maps a pod name to the role label it carries
// before the pass, where an absent name means an unlabelled pod. staleStatus is what the previous
// pass left in status.Primary.
func newObserveFixture(
	t *testing.T, cluster *fakeCluster, members int32, podRoles map[string]string, staleStatus string,
) *observeFixture {
	t.Helper()

	instance := &valkeyv1alpha1.ValkeyStandalone{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data", UID: "owner-uid", Generation: 1},
		Spec:       valkeyv1alpha1.ValkeyStandaloneSpec{Replicas: members - 1},
	}
	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: valkey.MembersName("cache"), Namespace: "data"},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &members,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "valkey"}},
		},
		Status: appsv1.StatefulSetStatus{Replicas: members, ReadyReplicas: members},
	}

	objects := []client.Object{instance, set}
	for ordinal := range members {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      valkey.PodName(valkey.MembersName("cache"), ordinal),
			Namespace: "data",
			Labels:    map[string]string{"app": "valkey"},
		}}
		if role, ok := podRoles[pod.Name]; ok {
			pod.Labels[valkey.LabelRole] = role
		}
		objects = append(objects, pod)
	}

	scheme := authScheme(t)
	return &observeFixture{
		reconciler: &ValkeyStandaloneReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
			Scheme: scheme,
			Dialer: cluster.dialer(),
		},
		instance: instance,
		status:   &valkeyv1alpha1.ValkeyStandaloneStatus{Primary: staleStatus},
	}
}

// observe runs one pass over the members.
func (f *observeFixture) observe(t *testing.T) (bool, error) {
	t.Helper()

	ready, err := f.reconciler.observeMembers(
		context.Background(), f.instance, f.status, credentials{}, f.instance.Spec.Replicas+1,
	)
	return ready, err
}

// roleOf reads the role label a pod carries, and whether it carries one at all.
func (f *observeFixture) roleOf(t *testing.T, ordinal int) (string, bool) {
	t.Helper()

	var pod corev1.Pod
	key := client.ObjectKey{Namespace: "data", Name: "cache-" + strconv.Itoa(ordinal)}
	if err := f.reconciler.Get(context.Background(), key, &pod); err != nil {
		t.Fatalf("read pod %s: %v", key.Name, err)
	}
	role, ok := pod.Labels[valkey.LabelRole]
	return role, ok
}

func TestObserveMembersTakesThePrimaryLabelOffInASplit(t *testing.T) {
	t.Parallel()

	// Two members hold data and both claim the primary role. The client Service selects on the
	// role label, so a pod that kept it would receive writes the other primary never sees.
	cluster := newFakeCluster()
	cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
	cluster.set("cache-1", withData(primary(90, "9.1.0"), 7))

	fixture := newObserveFixture(t, cluster, 2, map[string]string{
		"cache-0": string(valkey.RolePrimary),
		"cache-1": string(valkey.RoleReplica),
	}, "cache-0")

	ready, err := fixture.observe(t)
	if !errors.Is(err, errSplit) {
		t.Fatalf("observe error = %v, want errSplit", err)
	}
	if ready {
		t.Error("ready = true, want false in a split")
	}

	if role, labelled := fixture.roleOf(t, 0); labelled {
		t.Errorf("cache-0 role = %q, want the primary label removed", role)
	}
	if role, _ := fixture.roleOf(t, 1); role != string(valkey.RoleReplica) {
		t.Errorf("cache-1 role = %q, want the label it had before the pass", role)
	}
	if fixture.status.Primary != "" {
		t.Errorf("status primary = %q, want empty while no member is confirmed", fixture.status.Primary)
	}
}

func TestObserveMembersLeavesNoPrimaryLabelAfterAFailoverAndASplit(t *testing.T) {
	t.Parallel()

	// The sequence the ADR describes. The primary is lost, a replica is promoted, and the old
	// primary returns as its own primary. The client Service selects on the label, so any pod that
	// still carries it after the last pass receives writes.
	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")

	cluster := newFakeCluster()
	cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
	cluster.set("cache-1", replica(cache0, 100, true, "9.1.0"))

	fixture := newObserveFixture(t, cluster, 2, nil, "")

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if role, _ := fixture.roleOf(t, 0); role != string(valkey.RolePrimary) {
		t.Fatalf("pass 1: cache-0 role = %q, want primary", role)
	}

	gone := newFakeCluster()
	gone.set("cache-0", &fakeMember{DialError: errUnreachableForTest})
	gone.set("cache-1", withData(primary(100, "9.1.0"), 12))
	fixture.reconciler.Dialer = gone.dialer()

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if role, _ := fixture.roleOf(t, 1); role != string(valkey.RolePrimary) {
		t.Fatalf("pass 2: cache-1 role = %q, want primary", role)
	}
	if role, _ := fixture.roleOf(t, 0); role == string(valkey.RolePrimary) {
		t.Errorf("pass 2: unreachable cache-0 still carries %q, want the label removed", role)
	}

	back := newFakeCluster()
	back.set("cache-0", withData(primary(100, "9.1.0"), 12))
	back.set("cache-1", withData(primary(100, "9.1.0"), 15))
	fixture.reconciler.Dialer = back.dialer()

	if _, err := fixture.observe(t); !errors.Is(err, errSplit) {
		t.Fatalf("pass 3 error = %v, want errSplit", err)
	}
	for ordinal := range 2 {
		if role, _ := fixture.roleOf(t, ordinal); role == string(valkey.RolePrimary) {
			t.Errorf("pass 3: cache-%d carries %q, want no primary label in a split", ordinal, role)
		}
	}
}

func TestObserveMembersLabelsNoPodInASplitWithAnUnlabelledMember(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()
	cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
	cluster.set("cache-1", withData(primary(90, "9.1.0"), 7))

	fixture := newObserveFixture(t, cluster, 2, map[string]string{
		"cache-0": string(valkey.RolePrimary),
	}, "")

	if _, err := fixture.observe(t); !errors.Is(err, errSplit) {
		t.Fatalf("observe error = %v, want errSplit", err)
	}

	if _, labelled := fixture.roleOf(t, 1); labelled {
		t.Error("cache-1 carries a role label, want none while the members are split")
	}
}

func TestObserveMembersDropsAStalePrimaryFromTheStatus(t *testing.T) {
	t.Parallel()

	cache0 := valkey.PodFQDN("cache-0", "cache-headless", "data")
	cache1 := valkey.PodFQDN("cache-1", "cache-headless", "data")

	tests := []struct {
		name    string
		members map[string]*fakeMember
		want    string
	}{
		{
			name: "a late member is attached to the primary",
			members: map[string]*fakeMember{
				"cache-0": primary(100, "9.1.0"),
				"cache-1": replica(cache0, 100, true, "9.1.0"),
				"cache-2": primary(0, "9.1.0"),
			},
		},
		{
			name: "a replica is promoted because none is primary",
			members: map[string]*fakeMember{
				"cache-1": replica(cache0, 100, true, "9.1.0"),
				"cache-2": replica(cache1, 80, true, "9.1.0"),
			},
		},
		{
			name: "one primary is confirmed",
			members: map[string]*fakeMember{
				"cache-0": primary(100, "9.1.0"),
				"cache-1": replica(cache0, 100, true, "9.1.0"),
				"cache-2": replica(cache0, 100, true, "9.1.0"),
			},
			want: "cache-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cluster := newFakeCluster()
			for pod, member := range tt.members {
				cluster.set(pod, member)
			}
			// The previous pass saw cache-1 as the primary, which no member confirms now.
			fixture := newObserveFixture(t, cluster, 3, nil, "cache-1")

			if _, err := fixture.observe(t); err != nil {
				t.Fatalf("observe: %v", err)
			}

			if got := fixture.status.Primary; got != tt.want {
				t.Errorf("status primary = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestObserveMembersLabelsTheRolesOnceOnePrimaryRemains(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", replica(valkey.PodFQDN("cache-0", "cache-headless", "data"), 100, true, "9.1.0"))

	fixture := newObserveFixture(t, cluster, 2, nil, "")

	if _, err := fixture.observe(t); err != nil {
		t.Fatalf("observe: %v", err)
	}

	if role, _ := fixture.roleOf(t, 0); role != string(valkey.RolePrimary) {
		t.Errorf("cache-0 role = %q, want primary", role)
	}
	if role, _ := fixture.roleOf(t, 1); role != string(valkey.RoleReplica) {
		t.Errorf("cache-1 role = %q, want replica", role)
	}
}
