// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateOverrides(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		wantErr   bool
		wantNamed []string
	}{
		{
			name:      "empty is allowed",
			overrides: nil,
		},
		{
			name:      "unreserved directives pass",
			overrides: map[string]string{"maxmemory-policy": "allkeys-lru", "timeout": "300"},
		},
		{
			name:      "reserved directive is rejected",
			overrides: map[string]string{"port": "7000"},
			wantErr:   true,
			wantNamed: []string{"port"},
		},
		{
			name:      "case and whitespace do not get past the check",
			overrides: map[string]string{" ReQuirePass ": "hunter2"},
			wantErr:   true,
			wantNamed: []string{" ReQuirePass "},
		},
		{
			name: "every reserved directive is named, not just the first",
			overrides: map[string]string{
				"appendonly": "no",
				"dir":        "/tmp",
				"timeout":    "300",
			},
			wantErr:   true,
			wantNamed: []string{"appendonly", "dir"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateOverrides(tt.overrides)
			if tt.wantErr != (err != nil) {
				t.Fatalf("ValidateOverrides() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil {
				return
			}
			if !errors.Is(err, ErrReservedDirective) {
				t.Errorf("error does not wrap ErrReservedDirective: %v", err)
			}
			for _, name := range tt.wantNamed {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %q", err, name)
				}
			}
			if strings.Contains(err.Error(), "timeout") {
				t.Errorf("error %q names an unreserved directive", err)
			}
		})
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	// The rendered file is written on every reconcile. If the output varied with map iteration
	// order the members would restart forever, so equal input has to render byte for byte equal.
	s := Settings{
		Topology:      TopologyCluster,
		AppendOnly:    true,
		SnapshotRules: []string{"900 1", "300 10"},
		Overrides: map[string]string{
			"timeout":          "300",
			"maxmemory-policy": "allkeys-lru",
			"tcp-keepalive":    "60",
			"appendfilename-x": "ignored",
			"zz-last":          "1",
			"aa-first":         "1",
		},
	}

	first := Render(s)
	for range 20 {
		if got := Render(s); got != first {
			t.Fatalf("Render() is not deterministic:\nfirst:\n%s\ngot:\n%s", first, got)
		}
	}
}

func TestRenderMaxMemoryPolicy(t *testing.T) {
	tests := []struct {
		name     string
		settings Settings
		want     string
		absent   bool
	}{
		{
			name:     "the policy follows the derived limit",
			settings: Settings{Topology: TopologyStandalone, MaxMemory: 1024, MaxMemoryPolicy: "allkeys-lru"},
			want:     "maxmemory-policy allkeys-lru",
		},
		{
			name:     "an empty policy falls back to noeviction",
			settings: Settings{Topology: TopologyStandalone, MaxMemory: 1024},
			want:     "maxmemory-policy noeviction",
		},
		{
			// Without a limit there is nothing for a policy to decide about, and writing one
			// would suggest an eviction that never happens.
			name:     "no limit means no policy",
			settings: Settings{Topology: TopologyStandalone, MaxMemoryPolicy: "allkeys-lru"},
			want:     "maxmemory-policy",
			absent:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := Render(tt.settings)
			if tt.absent {
				if strings.Contains(out, tt.want) {
					t.Errorf("unexpected %q:\n%s", tt.want, out)
				}
				return
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("missing %q:\n%s", tt.want, out)
			}
		})
	}
}

func TestRenderOverridesComeLast(t *testing.T) {
	out := Render(Settings{
		Topology:  TopologyStandalone,
		MaxMemory: 1024,
		Overrides: map[string]string{"maxmemory": "2048"},
	})

	derived := strings.Index(out, "maxmemory 1024")
	override := strings.Index(out, "maxmemory 2048")
	if derived < 0 || override < 0 {
		t.Fatalf("expected both the derived and the overridden maxmemory:\n%s", out)
	}
	if override < derived {
		t.Errorf("override must come after the derived value so it wins:\n%s", out)
	}
}

func TestRenderAuth(t *testing.T) {
	out := Render(Settings{Topology: TopologyStandalone, Password: "hunter2"})

	// A replica authenticates with the same credential, so primaryauth has to be set too or
	// replication never starts.
	for _, want := range []string{"requirepass hunter2", "primaryauth hunter2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestRenderShapeIsTheConfigurationWithoutAuth(t *testing.T) {
	s := Settings{
		Topology:  TopologyCluster,
		TLS:       true,
		MaxMemory: 1024,
		Overrides: map[string]string{"timeout": "300"},
	}

	shape := RenderShape(Settings{
		Topology: s.Topology, TLS: s.TLS, MaxMemory: s.MaxMemory, Overrides: s.Overrides,
		Password: "hunter2",
	})
	if strings.Contains(shape, "hunter2") {
		t.Errorf("RenderShape() carries the password:\n%s", shape)
	}
	if want := Render(s); shape != want {
		t.Errorf("RenderShape() differs from Render() without a password:\ngot:\n%s\nwant:\n%s", shape, want)
	}

	// With a password only the two auth lines are added, in the same place as before.
	s.Password = "hunter2"
	withAuth := strings.ReplaceAll(Render(s), "requirepass hunter2\nprimaryauth hunter2\n", "")
	if withAuth != shape {
		t.Errorf("Render() with a password differs from the shape by more than the auth lines:\n%s", withAuth)
	}
}

func TestRenderTLS(t *testing.T) {
	tests := []struct {
		name        string
		settings    Settings
		wantContain []string
		wantAbsent  []string
	}{
		{
			name:     "tls alone keeps the plain port open",
			settings: Settings{Topology: TopologyStandalone, TLS: true},
			wantContain: []string{
				"port 6379",
				"tls-port 6380",
				"tls-auth-clients no",
				"tls-replication yes",
			},
			wantAbsent: []string{"port 0", "tls-cluster"},
		},
		{
			name:     "mutual tls closes the plain port",
			settings: Settings{Topology: TopologyStandalone, TLS: true, TLSAuthClients: true},
			wantContain: []string{
				"port 0",
				"tls-auth-clients yes",
			},
			wantAbsent: []string{"port 6379"},
		},
		{
			name:        "cluster mode secures the bus as well",
			settings:    Settings{Topology: TopologyCluster, TLS: true},
			wantContain: []string{"tls-cluster yes", "cluster-enabled yes"},
		},
		{
			name:        "tls off writes no tls directive",
			settings:    Settings{Topology: TopologyStandalone},
			wantContain: []string{"port 6379"},
			wantAbsent:  []string{"tls-port", "tls-cert-file"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := Render(tt.settings)
			for _, want := range tt.wantContain {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q:\n%s", want, out)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(out, absent) {
					t.Errorf("unexpected %q:\n%s", absent, out)
				}
			}
		})
	}
}

func TestRenderSnapshotRules(t *testing.T) {
	t.Run("no rules disables snapshotting explicitly", func(t *testing.T) {
		out := Render(Settings{Topology: TopologyStandalone, AppendOnly: true})
		if !strings.Contains(out, `save ""`) {
			t.Errorf("expected snapshotting to be turned off explicitly:\n%s", out)
		}
	})

	t.Run("rules are rendered in the given order", func(t *testing.T) {
		out := Render(Settings{
			Topology:      TopologyStandalone,
			SnapshotRules: []string{"900 1", "300 10"},
		})
		first := strings.Index(out, "save 900 1")
		second := strings.Index(out, "save 300 10")
		if first < 0 || second < 0 {
			t.Fatalf("expected both save rules:\n%s", out)
		}
		if second < first {
			t.Errorf("save rules reordered:\n%s", out)
		}
	})
}

func TestRenderAppendFsyncDefaults(t *testing.T) {
	out := Render(Settings{Topology: TopologyStandalone, AppendOnly: true})
	if !strings.Contains(out, "appendfsync everysec") {
		t.Errorf("expected the everysec default:\n%s", out)
	}

	out = Render(Settings{Topology: TopologyStandalone})
	if strings.Contains(out, "appendfsync") {
		t.Errorf("appendfsync is meaningless with the aof off:\n%s", out)
	}
}

func TestRenderNoPasswordLeaksWithoutAuth(t *testing.T) {
	out := Render(Settings{Topology: TopologyStandalone})
	for _, absent := range []string{"requirepass", "primaryauth", "aclfile"} {
		if strings.Contains(out, absent) {
			t.Errorf("unexpected %q with auth off:\n%s", absent, out)
		}
	}
}

func TestClusterBusPort(t *testing.T) {
	if got := ClusterBusPort(PortClient); got != 16379 {
		t.Errorf("ClusterBusPort(%d) = %d, want 16379", PortClient, got)
	}
}

func TestReservedDirectivesIsACopy(t *testing.T) {
	first := ReservedDirectives()
	first[0] = "mutated"
	if ReservedDirectives()[0] == "mutated" {
		t.Error("ReservedDirectives() exposes its backing array")
	}
}
