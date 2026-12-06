// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"log/slog"
	"strings"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// DefaultUser is the user a client gets when it authenticates with the instance password alone.
const DefaultUser = "default"

// ACLUser is one rendered user.
type ACLUser struct {
	// Name as it exists in Valkey.
	Name string
	// Password in clear. The rendered file is stored in a Secret for exactly this reason.
	Password string
	// Enabled maps to the on and off rules.
	Enabled bool
	// KeyPatterns, ChannelPatterns and CommandRules are passed through as upstream ACL syntax.
	KeyPatterns     []string
	ChannelPatterns []string
	CommandRules    []string
}

// String keeps the password out of %v and %s. ACLRules reads the field itself and is not
// affected.
func (u ACLUser) String() string {
	// A type without the methods, so formatting it does not call String again.
	type plain ACLUser
	shown := plain(u)
	shown.Password = RedactPassword(u.Password)
	return fmt.Sprintf("ACLUser%+v", shown)
}

// GoString keeps the password out of %#v.
func (u ACLUser) GoString() string { return u.String() }

// LogValue keeps the password out of a structured log record.
func (u ACLUser) LogValue() slog.Value { return slog.StringValue(u.String()) }

// ACLUserFromSpec turns a ValkeyUser spec and its resolved password into a renderable user.
func ACLUserFromSpec(spec valkeyv1alpha1.ValkeyUserSpec, password string) ACLUser {
	return ACLUser{
		Name:            spec.Username,
		Password:        password,
		Enabled:         spec.Enabled,
		KeyPatterns:     spec.ACL.KeyPatterns,
		ChannelPatterns: spec.ACL.ChannelPatterns,
		CommandRules:    spec.ACL.CommandRules,
	}
}

// ErrReservedUsername is returned when a ValkeyUser tries to redefine a user the operator owns.
var ErrReservedUsername = fmt.Errorf("username is owned by the operator")

// ValidateUsername rejects a name the operator renders itself. Letting a ValkeyUser define the
// default user would hand it the instance password and every permission, which is the opposite of
// what a scoped user is for.
func ValidateUsername(name string) error {
	if strings.EqualFold(strings.TrimSpace(name), DefaultUser) {
		return fmt.Errorf("%w: %q", ErrReservedUsername, name)
	}
	return nil
}

// ACLRules is the rule list for ACL SETUSER.
//
// Users are applied to the running members rather than written into an ACL file. An ACL file would
// have to be mounted from a Secret that two reconcilers both want to own, and because an ACL file
// and the user directives of a configuration file are mutually incompatible, having one would also
// mean dropping requirepass and defining the default user in the file. A member whose file is
// missing or lacks that entry then starts without the credential it is supposed to demand.
//
// Applying at runtime has one consequence worth stating: a member that restarts carries no users
// until the next reconcile re-applies them. That is seconds, and it is self healing by
// construction, which a file that drifted out of sync would not be.
//
// A user created by SETUSER starts with no permissions, so the rules only ever add. resetchannels
// is explicit because the channel default is itself a configuration option and would otherwise
// decide what a user may subscribe to.
func ACLRules(u ACLUser) []string {
	var rules []string

	if u.Enabled {
		rules = append(rules, "on")
	} else {
		rules = append(rules, "off")
	}

	if u.Password != "" {
		rules = append(rules, ">"+u.Password)
	} else {
		// Without this a user with no password would accept any password rather than none.
		rules = append(rules, "nopass")
	}

	rules = append(rules, "resetchannels")

	for _, pattern := range u.KeyPatterns {
		if pattern == "*" {
			rules = append(rules, "allkeys")
			continue
		}
		rules = append(rules, "~"+pattern)
	}

	for _, pattern := range u.ChannelPatterns {
		if pattern == "*" {
			rules = append(rules, "allchannels")
			continue
		}
		rules = append(rules, "&"+pattern)
	}

	return append(rules, u.CommandRules...)
}
