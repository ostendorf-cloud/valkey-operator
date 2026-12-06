// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func TestObjectLabelsCannotOverwriteSelectorLabels(t *testing.T) {
	// A user supplied label that lands on a selector key would detach a StatefulSet from its
	// pods, so the selector labels have to win.
	labels := ObjectLabels("cache", TopologySentinel, ComponentValkey, "9.1", map[string]string{
		LabelInstance:  "someone-elses",
		LabelName:      "not-valkey",
		LabelComponent: "wrong",
		"team":         "platform",
	})

	want := map[string]string{
		LabelName:      appName,
		LabelInstance:  "cache",
		LabelComponent: string(ComponentValkey),
		LabelManagedBy: managedBy,
		LabelTopology:  string(TopologySentinel),
		LabelVersion:   "9.1",
		"team":         "platform",
	}

	if len(labels) != len(want) {
		t.Fatalf("ObjectLabels() = %v, want %v", labels, want)
	}
	for key, value := range want {
		if labels[key] != value {
			t.Errorf("label %q = %q, want %q", key, labels[key], value)
		}
	}
}

func TestSelectorLabelsExcludeVersion(t *testing.T) {
	// A selector that changes on an upgrade orphans the pods it was meant to keep.
	if _, ok := SelectorLabels("cache", TopologyStandalone, ComponentValkey)[LabelVersion]; ok {
		t.Error("selector labels must not carry the version")
	}
}

func TestObjectLabelsWithoutVersion(t *testing.T) {
	if _, ok := ObjectLabels("cache", TopologyStandalone, ComponentValkey, "", nil)[LabelVersion]; ok {
		t.Error("an empty version must not render a label")
	}
}

func TestShardSelectorLabels(t *testing.T) {
	labels := ShardSelectorLabels("cache", 2)
	if labels[LabelShard] != "2" {
		t.Errorf("shard label = %q, want %q", labels[LabelShard], "2")
	}
	if labels[LabelTopology] != string(TopologyCluster) {
		t.Errorf("topology label = %q, want %q", labels[LabelTopology], TopologyCluster)
	}
}

func TestShardSelectorLabelsDoNotShareBacking(t *testing.T) {
	first := ShardSelectorLabels("cache", 0)
	second := ShardSelectorLabels("cache", 1)
	if first[LabelShard] == second[LabelShard] {
		t.Errorf("two shards got the same label: %q", first[LabelShard])
	}
}

func TestObjectNamesAreDistinctWithinAKind(t *testing.T) {
	// A name only has to be unique per kind. A StatefulSet and a Service may share one, and the
	// sentinel pair deliberately does. Two objects of the same kind sharing a name would have
	// one silently overwrite the other, which is what this guards.
	kinds := map[string]map[string]string{
		"StatefulSet": {
			"members":  MembersName("cache"),
			"sentinel": SentinelName("cache"),
			"shard-0":  ShardName("cache", 0),
			"shard-1":  ShardName("cache", 1),
		},
		"Service": {
			"client":   ClientServiceName("cache"),
			"headless": HeadlessServiceName("cache"),
			"sentinel": SentinelServiceName("cache"),
		},
		"Secret": {
			"config": ConfigSecretName("cache"),
			"auth":   AuthSecretName("cache"),
			"tls":    TLSSecretName("cache"),
		},
	}

	for kind, names := range kinds {
		t.Run(kind, func(t *testing.T) {
			seen := make(map[string]string, len(names))
			for purpose, name := range names {
				if other, clash := seen[name]; clash {
					t.Errorf("%s and %s both resolve to %q", purpose, other, name)
				}
				seen[name] = purpose
			}
		})
	}
}

func TestUserSecretNameSeparatesValkeyUsers(t *testing.T) {
	// Two ValkeyUsers for the username app on different instances are two objects with two
	// names. Their generated Secrets must not share one.
	user := func(name, target string) *valkeyv1alpha1.ValkeyUser {
		return &valkeyv1alpha1.ValkeyUser{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "data"},
			Spec: valkeyv1alpha1.ValkeyUserSpec{
				TargetRef: valkeyv1alpha1.TargetReference{Name: target},
				Username:  "app",
			},
		}
	}
	first := UserSecretName(user("cache-app", "cache"))
	second := UserSecretName(user("queue-app", "queue"))
	if first == second {
		t.Errorf("two ValkeyUsers resolve to the same secret %q", first)
	}
	if first != "cache-app-valkey-user" {
		t.Errorf("UserSecretName(cache-app) = %q, want cache-app-valkey-user", first)
	}
}

func TestClientServiceKeepsTheResourceName(t *testing.T) {
	// Applications connect to the resource name, so it has to stay the plain name.
	if got := ClientServiceName("cache"); got != "cache" {
		t.Errorf("ClientServiceName() = %q, want %q", got, "cache")
	}
}

func TestPodFQDN(t *testing.T) {
	got := PodFQDN(PodName(MembersName("cache"), 1), HeadlessServiceName("cache"), "data")
	want := "cache-1.cache-headless.data.svc.cluster.local"
	if got != want {
		t.Errorf("PodFQDN() = %q, want %q", got, want)
	}
}

func TestShardName(t *testing.T) {
	if got := ShardName("cache", 10); got != "cache-shard-10" {
		t.Errorf("ShardName() = %q, want %q", got, "cache-shard-10")
	}
}

func TestPodOrdinal(t *testing.T) {
	tests := []struct {
		pod  string
		want int32
		ok   bool
	}{
		{pod: PodName(MembersName("cache"), 0), want: 0, ok: true},
		{pod: PodName(MembersName("cache"), 10), want: 10, ok: true},
		{pod: PodName(ShardName("cache", 2), 3), want: 3, ok: true},
		// A name with a numeric part that is not an ordinal, so the caller has to fall back
		// rather than read the wrong number.
		{pod: "cache"},
		{pod: "cache-"},
		{pod: "cache-abc"},
		{pod: "cache-1x"},
		// An FQDN is not a pod name, so a caller that passes one gets a no rather than a
		// number read out of the domain.
		{pod: PodFQDN(PodName(MembersName("cache"), 1), HeadlessServiceName("cache"), "data")},
	}

	for _, tt := range tests {
		t.Run(tt.pod, func(t *testing.T) {
			got, ok := PodOrdinal(tt.pod)
			if ok != tt.ok {
				t.Fatalf("PodOrdinal(%q) ok = %v, want %v", tt.pod, ok, tt.ok)
			}
			if got != tt.want {
				t.Errorf("PodOrdinal(%q) = %d, want %d", tt.pod, got, tt.want)
			}
		})
	}
}
