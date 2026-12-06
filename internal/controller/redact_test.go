// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const testPassword = "hunter2-do-not-log"

func TestSecretBearingValuesRedactThePassword(t *testing.T) {
	tests := map[string]any{
		"credentials": credentials{Password: testPassword, SecretName: "cache-auth", Key: "password"},
		"dialOptions": dialOptions{Host: "cache-0", Port: 6379, Password: testPassword},
		"observeOptions": observeOptions{
			Namespace: "data", StatefulSetName: "cache", Port: 6379, Password: testPassword,
		},
	}

	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logged, nil))
			logger.Info("probe", "value", value)

			forms := map[string]string{
				"%v":   fmt.Sprintf("%v", value),
				"%+v":  fmt.Sprintf("%+v", value),
				"%s":   fmt.Sprint(value),
				"%#v":  fmt.Sprintf("%#v", value),
				"slog": logged.String(),
			}
			for form, got := range forms {
				if strings.Contains(got, testPassword) {
					t.Errorf("%s leaks the password: %s", form, got)
				}
				if !strings.Contains(got, redacted) {
					t.Errorf("%s does not show the redaction marker: %s", form, got)
				}
			}
		})
	}
}

func TestRedactionLeavesAnUnsetPasswordVisible(t *testing.T) {
	if got := (credentials{}).String(); strings.Contains(got, redacted) {
		t.Errorf("an empty password is reported as redacted: %s", got)
	}
	if got := (dialOptions{}).String(); strings.Contains(got, redacted) {
		t.Errorf("an empty password is reported as redacted: %s", got)
	}
}
