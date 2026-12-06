// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSettingsRedactThePasswordWhenFormatted(t *testing.T) {
	const password = "hunter2-do-not-log"
	settings := Settings{Topology: TopologyStandalone, Password: password}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("probe", "settings", settings)

	forms := map[string]string{
		"%v":   fmt.Sprintf("%v", settings),
		"%+v":  fmt.Sprintf("%+v", settings),
		"%s":   fmt.Sprint(settings),
		"%#v":  fmt.Sprintf("%#v", settings),
		"slog": logged.String(),
	}
	for form, got := range forms {
		if strings.Contains(got, password) {
			t.Errorf("%s leaks the password: %s", form, got)
		}
		if !strings.Contains(got, Redacted) {
			t.Errorf("%s does not show the redaction marker: %s", form, got)
		}
	}
}

func TestRenderStillUsesTheRealPassword(t *testing.T) {
	const password = "hunter2-do-not-log"
	rendered := Render(Settings{Topology: TopologyStandalone, Password: password})

	if !strings.Contains(rendered, "requirepass "+password) {
		t.Errorf("rendered configuration lacks the real password:\n%s", rendered)
	}
	if strings.Contains(rendered, Redacted) {
		t.Errorf("rendered configuration holds the redaction marker:\n%s", rendered)
	}
}

func TestSentinelSettingsRedactThePasswordWhenFormatted(t *testing.T) {
	const password = "hunter2-do-not-log"
	settings := SentinelSettings{GroupName: "cache", Password: password}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("probe", "settings", settings)

	forms := map[string]string{
		"%v":   fmt.Sprintf("%v", settings),
		"%+v":  fmt.Sprintf("%+v", settings),
		"%s":   fmt.Sprint(settings),
		"%#v":  fmt.Sprintf("%#v", settings),
		"slog": logged.String(),
	}
	for form, got := range forms {
		if strings.Contains(got, password) {
			t.Errorf("%s leaks the password: %s", form, got)
		}
		if !strings.Contains(got, Redacted) {
			t.Errorf("%s does not show the redaction marker: %s", form, got)
		}
	}
}

func TestRenderSentinelStillUsesTheRealPassword(t *testing.T) {
	const password = "hunter2-do-not-log"
	rendered := RenderSentinel(SentinelSettings{
		GroupName: "cache", PrimaryHost: "cache-0", PrimaryPort: 6379, Quorum: 2, Password: password,
	})

	if !strings.Contains(rendered, password) {
		t.Errorf("rendered sentinel configuration lacks the real password:\n%s", rendered)
	}
	if strings.Contains(rendered, Redacted) {
		t.Errorf("rendered sentinel configuration holds the redaction marker:\n%s", rendered)
	}
}

func TestACLUserRedactsThePasswordWhenFormatted(t *testing.T) {
	const password = "hunter2-do-not-log"
	user := ACLUser{Name: "app", Password: password, Enabled: true}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("probe", "user", user)

	forms := map[string]string{
		"%v":   fmt.Sprintf("%v", user),
		"%+v":  fmt.Sprintf("%+v", user),
		"%s":   fmt.Sprint(user),
		"%#v":  fmt.Sprintf("%#v", user),
		"slog": logged.String(),
	}
	for form, got := range forms {
		if strings.Contains(got, password) {
			t.Errorf("%s leaks the password: %s", form, got)
		}
		if !strings.Contains(got, Redacted) {
			t.Errorf("%s does not show the redaction marker: %s", form, got)
		}
	}
}

func TestACLRulesStillUseTheRealPassword(t *testing.T) {
	const password = "hunter2-do-not-log"
	rules := ACLRules(ACLUser{Name: "app", Password: password, Enabled: true})

	joined := strings.Join(rules, " ")
	if !strings.Contains(joined, ">"+password) {
		t.Errorf("ACL rules lack the real password: %v", rules)
	}
	if strings.Contains(joined, Redacted) {
		t.Errorf("ACL rules hold the redaction marker: %v", rules)
	}
}

func TestRedactPasswordKeepsUnsetVisible(t *testing.T) {
	if got := RedactPassword(""); got != "" {
		t.Errorf("RedactPassword(empty) = %q, want empty", got)
	}
}
