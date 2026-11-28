// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func observeOpts() observeOptions {
	return observeOptions{
		Namespace:       "data",
		StatefulSetName: "cache",
		HeadlessService: "cache-headless",
		Replicas:        3,
	}
}

func TestObserveMembersReadsRolesFromTheMembers(t *testing.T) {
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))
	cluster.set("cache-2", replica("cache-0.cache-headless.data.svc.cluster.local", 90, true, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if got.Primary != "cache-0" {
		t.Errorf("Primary = %q, want cache-0", got.Primary)
	}
	if got.Reachable() != 3 {
		t.Errorf("Reachable() = %d, want 3", got.Reachable())
	}
	if got.InSyncReplicas != 2 {
		t.Errorf("InSyncReplicas = %d, want 2", got.InSyncReplicas)
	}
	if len(got.Unreachable) != 0 {
		t.Errorf("Unreachable = %v, want none", got.Unreachable)
	}
	if got.Split() {
		t.Error("Split() = true, want false")
	}
	if got.Members[0].Version != "9.1.0" {
		t.Errorf("version = %q, want 9.1.0", got.Members[0].Version)
	}
}

func TestObserveMembersCountsALinkDownReplicaAsOutOfSync(t *testing.T) {
	// A replica whose link is down serves stale data, so it must not be counted as a usable
	// copy of the primary.
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", replica("cache-0.cache-headless.data.svc.cluster.local", 50, false, "9.1.0"))
	cluster.set("cache-2", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if got.InSyncReplicas != 1 {
		t.Errorf("InSyncReplicas = %d, want 1", got.InSyncReplicas)
	}
	// It is still reachable and still reported, so an operator can see why it does not count.
	if got.Reachable() != 3 {
		t.Errorf("Reachable() = %d, want 3", got.Reachable())
	}
	for _, member := range got.Members {
		if member.Name == "cache-1" && member.Ready {
			t.Error("a replica with its link down must not be reported ready")
		}
	}
}

func TestObserveMembersRecordsUnreachableMembers(t *testing.T) {
	tests := []struct {
		name   string
		broken *fakeMember
	}{
		{name: "connection refused", broken: &fakeMember{DialError: errors.New("connection refused")}},
		{name: "answers but the command fails", broken: &fakeMember{InfoError: errors.New("NOAUTH")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", tt.broken)
			cluster.set("cache-2", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))

			got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

			if !slices.Contains(got.Unreachable, "cache-1") {
				t.Errorf("Unreachable = %v, want cache-1", got.Unreachable)
			}
			// One bad member must not hide the others: a partial observation is still worth
			// acting on, and the status says which pod is missing.
			if got.Primary != "cache-0" {
				t.Errorf("Primary = %q, want cache-0", got.Primary)
			}
			if got.Reachable() != 2 {
				t.Errorf("Reachable() = %d, want 2", got.Reachable())
			}
		})
	}
}

func TestObserveMembersDetectsTwoPrimaries(t *testing.T) {
	// Two members claiming the primary role means the data has already diverged or is about to.
	// The reconciler has to see this rather than pick one and write to it.
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", primary(90, "9.1.0"))
	cluster.set("cache-2", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if !got.Split() {
		t.Error("Split() = false, want true with two primaries")
	}
	if got.Primary != "" {
		t.Errorf("Primary = %q, want empty while the members disagree", got.Primary)
	}
	if len(got.Primaries) != 2 {
		t.Errorf("Primaries = %v, want two", got.Primaries)
	}
}

func TestClaimedPrimary(t *testing.T) {
	// The tie breaker for a split this reconciler has to resolve on its own: the member the
	// status already names is the one clients have been writing to.
	tests := []struct {
		name      string
		published string
		primaries []string
		want      string
	}{
		{
			name:      "the published primary is claiming the role",
			published: "cache-1",
			primaries: []string{"cache-0", "cache-1"},
			want:      "cache-1",
		},
		{
			name:      "the published primary is not among them",
			published: "cache-2",
			primaries: []string{"cache-0", "cache-1"},
		},
		{
			name:      "nothing was ever published",
			primaries: []string{"cache-0", "cache-1"},
		},
		{name: "nobody claims the role", published: "cache-0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := claimedPrimary(tt.published, observation{Primaries: tt.primaries})
			if got != tt.want {
				t.Errorf("claimedPrimary(%q, %v) = %q, want %q",
					tt.published, tt.primaries, got, tt.want)
			}
		})
	}
}

func TestObservationUnformed(t *testing.T) {
	// A new set is a row of primaries holding nothing, which must not be mistaken for members
	// that disagree: refusing to act on it would leave every fresh instance unusable, and
	// acting on a real disagreement would throw away data.
	tests := []struct {
		name     string
		members  map[string]*fakeMember
		unformed bool
	}{
		{
			name: "every member is an empty primary",
			members: map[string]*fakeMember{
				"cache-0": primary(0, "9.1.0"),
				"cache-1": primary(0, "9.1.0"),
				"cache-2": primary(0, "9.1.0"),
			},
			unformed: true,
		},
		{
			name: "one of them holds keys",
			members: map[string]*fakeMember{
				"cache-0": withData(primary(0, "9.1.0"), 1),
				"cache-1": primary(0, "9.1.0"),
				"cache-2": primary(0, "9.1.0"),
			},
		},
		{
			name: "one of them already has a replica attached",
			members: map[string]*fakeMember{
				"cache-0": withReplicas(primary(0, "9.1.0"), 1),
				"cache-1": primary(0, "9.1.0"),
				"cache-2": primary(0, "9.1.0"),
			},
		},
		{
			name: "a formed instance is not unformed",
			members: map[string]*fakeMember{
				"cache-0": primary(100, "9.1.0"),
				"cache-1": replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"),
				"cache-2": replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newFakeCluster()
			for pod, member := range tt.members {
				cluster.set(pod, member)
			}

			got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

			if got.Unformed() != tt.unformed {
				t.Errorf("Unformed() = %v, want %v", got.Unformed(), tt.unformed)
			}
		})
	}
}

func TestObservationUnformedNeedsMoreThanOneMember(t *testing.T) {
	// A single member is its own primary for good, so there is nothing to form and nothing to
	// mistake for a disagreement.
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(0, "9.1.0"))

	opts := observeOpts()
	opts.Replicas = 1
	got := observeMembers(context.Background(), cluster.dialer(), opts)

	if got.Unformed() {
		t.Error("Unformed() = true, want false for a lone member")
	}
}

func TestObservationUnformedNeedsEveryMemberToAnswer(t *testing.T) {
	// A member that is still loading its dataset answers its connection but fails the command,
	// and one that failed its INFO may hold data. It says nothing about being empty, so the rest
	// being empty primaries is no proof that the set was never formed: bootstrapping from the
	// ones that did answer would later meet the data of the one that did not.
	tests := []struct {
		name   string
		absent *fakeMember
	}{
		{
			name:   "one member is loading",
			absent: &fakeMember{InfoError: errors.New("LOADING Valkey is loading the dataset in memory")},
		},
		{
			name:   "one member refuses the connection",
			absent: &fakeMember{DialError: errors.New("connection refused")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newFakeCluster()
			cluster.set("cache-0", primary(0, "9.1.0"))
			cluster.set("cache-1", primary(0, "9.1.0"))
			cluster.set("cache-2", tt.absent)

			got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

			if !slices.Equal(got.Unreachable, []string{"cache-2"}) {
				t.Fatalf("Unreachable = %v, want [cache-2]", got.Unreachable)
			}
			if got.Unformed() {
				t.Error("Unformed() = true, want false while a member has not answered")
			}
			// What did answer is still empty, so pointing it at a primary loses nothing.
			if want := []string{"cache-0", "cache-1"}; !slices.Equal(got.Unattached(), want) {
				t.Errorf("Unattached() = %v, want %v", got.Unattached(), want)
			}
		})
	}
}

func TestElectBootstrapPrimaryTakesTheLowestOrdinal(t *testing.T) {
	cluster := newFakeCluster()
	for _, pod := range []string{"cache-0", "cache-1", "cache-2"} {
		cluster.set(pod, primary(0, "9.1.0"))
	}

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if elected := electBootstrapPrimary(got); elected != "cache-0" {
		t.Errorf("electBootstrapPrimary() = %q, want cache-0", elected)
	}
}

func TestElectBootstrapPrimarySkipsAnUnreachableLowerOrdinal(t *testing.T) {
	cluster := newFakeCluster()
	cluster.set("cache-0", &fakeMember{DialError: errors.New("connection refused")})
	cluster.set("cache-1", primary(0, "9.1.0"))
	cluster.set("cache-2", primary(0, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if elected := electBootstrapPrimary(got); elected != "cache-1" {
		t.Errorf("electBootstrapPrimary() = %q, want cache-1", elected)
	}
}

func TestLowerOrdinalComparesNumbers(t *testing.T) {
	// Sorted as text, cache-10 comes before cache-2, which would quietly elect the wrong member
	// in any set past ten.
	if !lowerOrdinal("cache-2", "cache-10") {
		t.Error("lowerOrdinal(cache-2, cache-10) = false, want true")
	}
	if lowerOrdinal("cache-10", "cache-2") {
		t.Error("lowerOrdinal(cache-10, cache-2) = true, want false")
	}
	if !lowerOrdinal("alpha", "beta") {
		t.Error("lowerOrdinal falls back to the name when there is no ordinal")
	}
}

func TestObserveMembersWithNoPrimary(t *testing.T) {
	cluster := newFakeCluster()
	for _, pod := range []string{"cache-0", "cache-1", "cache-2"} {
		cluster.set(pod, replica("gone.cache-headless.data.svc.cluster.local", 10, false, "9.1.0"))
	}

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if got.Primary != "" {
		t.Errorf("Primary = %q, want empty", got.Primary)
	}
	if got.Split() {
		t.Error("Split() = true, want false with no primary at all")
	}
}

func TestObserveMembersClosesEveryConnection(t *testing.T) {
	// A reconcile runs on every change. Leaking a connection per member per pass exhausts the
	// operator's file descriptors long before anyone notices.
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))
	cluster.set("cache-2", replica("cache-0.cache-headless.data.svc.cluster.local", 100, true, "9.1.0"))

	observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if cluster.Closed != 3 {
		t.Errorf("closed %d connections, want 3", cluster.Closed)
	}
}

func TestElectPrimaryPicksTheHighestOffset(t *testing.T) {
	// The member holding the most of what the old primary acknowledged loses the least data.
	cluster := newFakeCluster()
	cluster.set("cache-0", replica("gone", 10, false, "9.1.0"))
	cluster.set("cache-1", replica("gone", 500, false, "9.1.0"))
	cluster.set("cache-2", replica("gone", 300, false, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if elected := electPrimary(got); elected != "cache-1" {
		t.Errorf("electPrimary() = %q, want cache-1, the furthest ahead", elected)
	}
}

func TestElectPrimaryIsDeterministicOnATie(t *testing.T) {
	cluster := newFakeCluster()
	for _, pod := range []string{"cache-0", "cache-1", "cache-2"} {
		cluster.set(pod, replica("gone", 100, false, "9.1.0"))
	}

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	for range 20 {
		if elected := electPrimary(got); elected != "cache-0" {
			t.Fatalf("electPrimary() = %q, want the lowest ordinal on a tie", elected)
		}
	}
}

func TestElectPrimarySkipsAnExistingPrimary(t *testing.T) {
	// Election is only for the case where nothing is primary. A member already holding the role
	// is not a candidate to promote.
	cluster := newFakeCluster()
	cluster.set("cache-0", primary(100, "9.1.0"))
	cluster.set("cache-1", replica("cache-0", 90, true, "9.1.0"))
	cluster.set("cache-2", replica("cache-0", 80, true, "9.1.0"))

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if elected := electPrimary(got); elected == "cache-0" {
		t.Error("electPrimary() returned the member that is already primary")
	}
}

func TestElectPrimaryWithNoCandidates(t *testing.T) {
	cluster := newFakeCluster()
	cluster.set("cache-0", &fakeMember{DialError: errors.New("down")})
	cluster.set("cache-1", &fakeMember{DialError: errors.New("down")})
	cluster.set("cache-2", &fakeMember{DialError: errors.New("down")})

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if elected := electPrimary(got); elected != "" {
		t.Errorf("electPrimary() = %q, want empty when nothing answered", elected)
	}
}

func TestObserveMembersNormalisesTheLegacyRoleNames(t *testing.T) {
	cluster := newFakeCluster()
	cluster.set("cache-0", &fakeMember{Replication: valkey.Replication{
		Role: valkey.NormaliseRole("master"), LinkUp: true,
	}})
	cluster.set("cache-1", &fakeMember{Replication: valkey.Replication{
		Role: valkey.NormaliseRole("slave"), LinkUp: true,
	}})
	cluster.set("cache-2", &fakeMember{DialError: errors.New("down")})

	got := observeMembers(context.Background(), cluster.dialer(), observeOpts())

	if got.Primary != "cache-0" {
		t.Errorf("Primary = %q, want cache-0", got.Primary)
	}
	if got.InSyncReplicas != 1 {
		t.Errorf("InSyncReplicas = %d, want 1", got.InSyncReplicas)
	}
}

func TestPodFromFQDN(t *testing.T) {
	tests := map[string]string{
		"cache-0.cache-headless.data.svc.cluster.local": "cache-0",
		"cache-0": "cache-0",
	}
	for host, want := range tests {
		if got := podFromFQDN(host); got != want {
			t.Errorf("podFromFQDN(%q) = %q, want %q", host, got, want)
		}
	}
}
