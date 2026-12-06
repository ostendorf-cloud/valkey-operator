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

func TestRedactPasswordKeepsUnsetVisible(t *testing.T) {
	if got := RedactPassword(""); got != "" {
		t.Errorf("RedactPassword(empty) = %q, want empty", got)
	}
}
