// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGeneratePassword(t *testing.T) {
	password, err := GeneratePassword()
	if err != nil {
		t.Fatalf("GeneratePassword() unexpected error: %v", err)
	}

	// 32 bytes in raw base64url is 43 characters.
	if len(password) != 43 {
		t.Errorf("length = %d, want 43", len(password))
	}

	// A space or a quote would truncate the requirepass directive and leave the instance
	// reachable with a password nobody intended.
	for _, bad := range []string{" ", "\t", "\n", "\"", "'", "#", "\\", "+", "/", "="} {
		if strings.Contains(password, bad) {
			t.Errorf("password %q contains %q, which is unsafe in valkey.conf", password, bad)
		}
	}
}

func TestGeneratePasswordIsNotRepeated(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for range 100 {
		password, err := GeneratePassword()
		if err != nil {
			t.Fatalf("GeneratePassword() unexpected error: %v", err)
		}
		if _, clash := seen[password]; clash {
			t.Fatalf("GeneratePassword() returned %q twice", password)
		}
		seen[password] = struct{}{}
	}
}

func TestGeneratedPasswordSurvivesRendering(t *testing.T) {
	// The generated password ends up in valkey.conf verbatim, so it has to come back out as one
	// token on the requirepass line.
	password, err := GeneratePassword()
	if err != nil {
		t.Fatalf("GeneratePassword() unexpected error: %v", err)
	}

	out := Render(Settings{Topology: TopologyStandalone, Password: password})

	var line string
	for _, candidate := range strings.Split(out, "\n") {
		if strings.HasPrefix(candidate, "requirepass ") {
			line = candidate
			break
		}
	}
	if line == "" {
		t.Fatalf("no requirepass line in:\n%s", out)
	}
	if fields := strings.Fields(line); len(fields) != 2 || fields[1] != password {
		t.Errorf("requirepass line = %q, want exactly two tokens ending in the password", line)
	}
}

func TestAuthSecret(t *testing.T) {
	got := AuthSecret("cache", "data", "password", "hunter2", map[string]string{"team": "platform"})

	if got.Name != AuthSecretName("cache") {
		t.Errorf("Name = %q, want %q", got.Name, AuthSecretName("cache"))
	}
	if got.Namespace != "data" {
		t.Errorf("Namespace = %q, want %q", got.Namespace, "data")
	}
	if got.Type != corev1.SecretTypeOpaque {
		t.Errorf("Type = %q, want %q", got.Type, corev1.SecretTypeOpaque)
	}
	if string(got.Data["password"]) != "hunter2" {
		t.Errorf("password = %q, want %q", got.Data["password"], "hunter2")
	}
	if got.Labels["team"] != "platform" {
		t.Error("labels were dropped")
	}
}

func TestAuthSecretHonoursTheKeyName(t *testing.T) {
	got := AuthSecret("cache", "data", "valkey-password", "hunter2", nil)
	if _, ok := got.Data["valkey-password"]; !ok {
		t.Errorf("keys = %v, want the configured key name", got.Data)
	}
	if _, ok := got.Data["password"]; ok {
		t.Error("the default key must not be written when another one is configured")
	}
}

func TestConfigSecret(t *testing.T) {
	rendered := Render(Settings{Topology: TopologyStandalone, Password: "hunter2"})
	got := ConfigSecret("cache", "data", rendered, nil)

	if got.Name != ConfigSecretName("cache") {
		t.Errorf("Name = %q, want %q", got.Name, ConfigSecretName("cache"))
	}
	if string(got.Data[ConfigFile]) != rendered {
		t.Error("the rendered configuration was not stored under valkey.conf")
	}
}

func TestPasswordFromSecret(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "data"},
		Data:       map[string][]byte{"password": []byte("hunter2")},
	}

	got, err := PasswordFromSecret(secret, "password")
	if err != nil {
		t.Fatalf("PasswordFromSecret() unexpected error: %v", err)
	}
	if got != "hunter2" {
		t.Errorf("got %q, want %q", got, "hunter2")
	}
}

func TestPasswordFromSecretErrors(t *testing.T) {
	tests := []struct {
		name   string
		secret *corev1.Secret
		key    string
	}{
		{
			name:   "nil secret",
			secret: nil,
			key:    "password",
		},
		{
			name: "missing key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "data"},
				Data:       map[string][]byte{"other": []byte("hunter2")},
			},
			key: "password",
		},
		{
			// An empty value would otherwise be passed on and surface much later as an
			// authentication failure against the member.
			name: "empty value",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "data"},
				Data:       map[string][]byte{"password": {}},
			},
			key: "password",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := PasswordFromSecret(tt.secret, tt.key); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}
