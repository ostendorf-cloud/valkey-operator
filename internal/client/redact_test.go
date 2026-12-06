// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func TestOptionsRedactThePasswordWhenFormatted(t *testing.T) {
	const password = "hunter2-do-not-log"
	opts := Options{Host: "cache-0", Port: 6379, Username: "app", Password: password}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("probe", "options", opts)

	forms := map[string]string{
		"%v":   fmt.Sprintf("%v", opts),
		"%+v":  fmt.Sprintf("%+v", opts),
		"%s":   fmt.Sprint(opts),
		"%#v":  fmt.Sprintf("%#v", opts),
		"slog": logged.String(),
	}
	for form, got := range forms {
		if strings.Contains(got, password) {
			t.Errorf("%s leaks the password: %s", form, got)
		}
		if !strings.Contains(got, valkey.Redacted) {
			t.Errorf("%s does not show the redaction marker: %s", form, got)
		}
	}
}
