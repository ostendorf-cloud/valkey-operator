// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Redacted stands in for a password in every formatted form of a value that carries one.
const Redacted = "[REDACTED]"

// RedactPassword returns Redacted for a set password and the empty string for an unset one, so a
// log line still tells an instance without authentication from one with it.
func RedactPassword(password string) string {
	if password == "" {
		return ""
	}
	return Redacted
}

// passwordBytes is the entropy behind a generated password. 32 bytes is 256 bits, which is beyond
// anything that matters here and costs nothing.
const passwordBytes = 32

// GeneratePassword returns a password safe to write into valkey.conf.
//
// base64url rather than plain base64: the alphabet is letters, digits, "-" and "_", so the value
// needs no quoting in a configuration file and survives being passed through a shell. A password
// containing a space or a quote would silently truncate the requirepass directive.
func GeneratePassword() (string, error) {
	buf := make([]byte, passwordBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// AuthSecret holds the password for an instance. It is created only when the spec references no
// Secret of its own, and the operator never rewrites an existing one: regenerating a password on
// a reconcile would lock out every client that already read it.
func AuthSecret(instance, namespace, passwordKey, password string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      AuthSecretName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			passwordKey: []byte(password),
		},
	}
}

// ConfigSecret holds the rendered valkey.conf. A Secret and not a ConfigMap, because Valkey has no
// file based requirepass and the password is therefore part of the file.
func ConfigSecret(instance, namespace, rendered string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ConfigSecretName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			ConfigFile: []byte(rendered),
		},
	}
}

// PasswordFromSecret reads the password out of a Secret, naming what is missing rather than
// returning an empty password that would later fail as an authentication error.
func PasswordFromSecret(secret *corev1.Secret, key string) (string, error) {
	if secret == nil {
		return "", fmt.Errorf("read password: secret is nil")
	}
	value, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("read password: secret %s/%s has no key %q", secret.Namespace, secret.Name, key)
	}
	if len(value) == 0 {
		return "", fmt.Errorf("read password: secret %s/%s has an empty %q", secret.Namespace, secret.Name, key)
	}
	return string(value), nil
}
