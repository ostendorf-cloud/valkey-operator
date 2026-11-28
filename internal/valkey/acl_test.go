// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"slices"
	"strings"
	"testing"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func TestValidateUsername(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{name: "app", wantErr: false},
		{name: "default", wantErr: true},
		{name: "DEFAULT", wantErr: true},
		{name: " default ", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUsername(tt.name)
			if tt.wantErr != (err != nil) {
				t.Fatalf("ValidateUsername(%q) error = %v, wantErr %v", tt.name, err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrReservedUsername) {
				t.Errorf("error does not wrap ErrReservedUsername: %v", err)
			}
		})
	}
}

func TestACLRules(t *testing.T) {
	got := ACLRules(ACLUser{
		Name:            "app",
		Password:        "secret",
		Enabled:         true,
		KeyPatterns:     []string{"cache:*"},
		ChannelPatterns: []string{"events:*"},
		CommandRules:    []string{"+@read", "+@write"},
	})

	want := []string{"on", ">secret", "resetchannels", "~cache:*", "&events:*", "+@read", "+@write"}
	if !slices.Equal(got, want) {
		t.Errorf("ACLRules() = %v, want %v", got, want)
	}
}

func TestACLRulesDoNotCarryTheUsername(t *testing.T) {
	// ACL SETUSER already names the user; repeating it in the rules would be read as a rule.
	got := ACLRules(ACLUser{Name: "app", Password: "secret", Enabled: true})
	for _, rule := range got {
		if rule == "app" || rule == "user" {
			t.Errorf("rules = %v, want them to start after the username", got)
		}
	}
}

func TestACLRulesDisabledUser(t *testing.T) {
	// off keeps the definition but locks the account out, which is what spec.enabled false is
	// for.
	got := ACLRules(ACLUser{Name: "app", Password: "secret"})
	if got[0] != "off" {
		t.Errorf("rules = %v, want them to start with off", got)
	}
}

func TestACLRulesWithoutPasswordGetNopass(t *testing.T) {
	// Without an explicit nopass a user with no password hash accepts any password.
	got := ACLRules(ACLUser{Name: "app", Enabled: true})
	if !slices.Contains(got, "nopass") {
		t.Errorf("rules = %v, want nopass", got)
	}
}

func TestACLRulesResetChannelsExplicitly(t *testing.T) {
	// The channel default is itself a configuration option, so leaving it implicit would let
	// acl-pubsub-default decide what a user can subscribe to.
	got := ACLRules(ACLUser{Name: "app", Password: "x", Enabled: true})

	reset := slices.Index(got, "resetchannels")
	if reset < 0 {
		t.Fatalf("rules = %v, want resetchannels", got)
	}

	// And it has to come before any channel grant, or it would undo it.
	for i, rule := range got {
		if strings.HasPrefix(rule, "&") && i < reset {
			t.Errorf("rules = %v, want resetchannels before the channel grants", got)
		}
	}
}

func TestACLRulesWildcardsUseTheKeywordForm(t *testing.T) {
	got := ACLRules(ACLUser{
		Name:            "app",
		Password:        "x",
		Enabled:         true,
		KeyPatterns:     []string{"*"},
		ChannelPatterns: []string{"*"},
	})

	for _, want := range []string{"allkeys", "allchannels"} {
		if !slices.Contains(got, want) {
			t.Errorf("rules = %v, want %q", got, want)
		}
	}
	for _, unwanted := range []string{"~*", "&*"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("rules = %v, want the keyword form rather than %q", got, unwanted)
		}
	}
}

func TestACLRulesIsDeterministic(t *testing.T) {
	user := ACLUser{
		Name:            "app",
		Password:        "x",
		Enabled:         true,
		KeyPatterns:     []string{"a:*", "b:*"},
		ChannelPatterns: []string{"c:*"},
		CommandRules:    []string{"+@read"},
	}

	first := ACLRules(user)
	for range 20 {
		if !slices.Equal(ACLRules(user), first) {
			t.Fatal("ACLRules() is not deterministic")
		}
	}
}

func TestACLRulesDoesNotMutateItsInput(t *testing.T) {
	commands := []string{"+@read"}
	user := ACLUser{Name: "app", Password: "x", Enabled: true, CommandRules: commands}

	_ = ACLRules(user)

	if !slices.Equal(commands, []string{"+@read"}) {
		t.Errorf("ACLRules mutated the command rules it was given: %v", commands)
	}
}

func TestConfigAlwaysWritesRequirepassWithAPassword(t *testing.T) {
	// There is no aclfile to conflict with it any more, so the default user's credential is
	// always the one the configuration sets.
	out := Render(Settings{Topology: TopologyStandalone, Password: "hunter2"})

	for _, want := range []string{"requirepass hunter2", "primaryauth hunter2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "aclfile") {
		t.Errorf("unexpected aclfile:\n%s", out)
	}
}

func TestACLUserFromSpec(t *testing.T) {
	spec := valkeyv1alpha1.ValkeyUserSpec{
		Username: "app",
		Enabled:  true,
		ACL: valkeyv1alpha1.ACLSpec{
			KeyPatterns:     []string{"cache:*"},
			ChannelPatterns: []string{"events:*"},
			CommandRules:    []string{"+@read"},
		},
	}

	got := ACLUserFromSpec(spec, "secret")

	if got.Name != "app" || got.Password != "secret" || !got.Enabled {
		t.Errorf("ACLUserFromSpec() = %+v", got)
	}
	if !slices.Equal(got.KeyPatterns, []string{"cache:*"}) {
		t.Errorf("KeyPatterns = %v", got.KeyPatterns)
	}
	if !slices.Equal(got.ChannelPatterns, []string{"events:*"}) {
		t.Errorf("ChannelPatterns = %v", got.ChannelPatterns)
	}
}
