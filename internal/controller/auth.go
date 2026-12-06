// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// credentials are the resolved password and the Secret it came from.
type credentials struct {
	// Password is empty when authentication is off.
	Password string
	// SecretName is the Secret holding it, reported in the status so an application knows where
	// to look without the operator having to document a naming rule.
	SecretName string
	// Key inside that Secret.
	Key string
	// Version is the resourceVersion of that Secret as read by this pass. It changes whenever the
	// Secret does, which makes it the change trigger for the pods without reading the value.
	Version string
	// TLS is the client side of the instance's transport security, nil when it serves plain.
	// Resolved from a Secret like the password, and carried alongside it because every dial that
	// needs one needs the other.
	TLS *tls.Config
}

// redacted stands in for a password in every formatted form of a value that carries one.
const redacted = "[REDACTED]"

// secretValue reports a password as redacted, or as unset so that a log still tells the two apart.
func secretValue(password string) string {
	if password == "" {
		return ""
	}
	return redacted
}

// String keeps the password out of %v and %s, and so out of a log line that formats the value.
func (c credentials) String() string {
	return fmt.Sprintf("credentials{Password:%s SecretName:%s Key:%s Version:%s TLS:%t}",
		secretValue(c.Password), c.SecretName, c.Key, c.Version, c.TLS != nil)
}

// GoString keeps the password out of %#v.
func (c credentials) GoString() string { return c.String() }

// LogValue keeps the password out of a structured log record.
func (c credentials) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("password", secretValue(c.Password)),
		slog.String("secretName", c.SecretName),
		slog.String("key", c.Key),
		slog.String("version", c.Version),
		slog.Bool("tls", c.TLS != nil),
	)
}

// resolveAuth returns the password for an instance, generating one when the spec references no
// Secret.
//
// A generated Secret is written once and then only read. Regenerating it on a later reconcile
// would lock out every client that already holds the old password, which is why an existing
// Secret is never overwritten here.
func resolveAuth(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	owner client.Object,
	spec valkeyv1alpha1.AuthSpec,
	labels map[string]string,
) (credentials, error) {
	if !spec.Enabled {
		return credentials{}, nil
	}

	key := spec.PasswordKey
	if key == "" {
		key = "password"
	}

	namespace := owner.GetNamespace()

	// A referenced Secret belongs to the user: it is read, never created and never rewritten.
	if spec.SecretRef != nil {
		var secret corev1.Secret
		name := types.NamespacedName{Namespace: namespace, Name: spec.SecretRef.Name}
		if err := c.Get(ctx, name, &secret); err != nil {
			return credentials{}, fmt.Errorf("read auth secret %s: %w", name, err)
		}
		password, err := valkey.PasswordFromSecret(&secret, key)
		if err != nil {
			return credentials{}, err
		}
		return credentials{
			Password: password, SecretName: secret.Name, Key: key, Version: secret.ResourceVersion,
		}, nil
	}

	generatedName := valkey.AuthSecretName(owner.GetName())
	name := types.NamespacedName{Namespace: namespace, Name: generatedName}

	var existing corev1.Secret
	err := c.Get(ctx, name, &existing)
	switch {
	case err == nil:
		return credentialsFromGenerated(&existing, generatedName, key)

	case apierrors.IsNotFound(err):
		password, genErr := valkey.GeneratePassword()
		if genErr != nil {
			return credentials{}, genErr
		}
		secret := valkey.AuthSecret(owner.GetName(), namespace, key, password, labels)
		if refErr := controllerutil.SetControllerReference(owner, secret, scheme); refErr != nil {
			return credentials{}, fmt.Errorf("set owner on auth secret %s: %w", name, refErr)
		}

		// Create rather than apply: two reconciles racing here must not both win and leave two
		// different passwords behind. Applying with ForceOwnership succeeds for both, and the
		// second write replaces the password the first caller has already handed out. A Create
		// has exactly one winner.
		createErr := c.Create(ctx, secret, fieldOwner)
		switch {
		case createErr == nil:
			return credentials{
				Password: password, SecretName: generatedName, Key: key, Version: secret.ResourceVersion,
			}, nil

		case apierrors.IsAlreadyExists(createErr):
			// The other pass won. Its password is the one that counts, and the one generated
			// here is dropped without ever having left this function.
			return readGeneratedAuth(ctx, c, name, generatedName, key)

		default:
			return credentials{}, fmt.Errorf("create auth secret %s: %w", name, createErr)
		}

	default:
		return credentials{}, fmt.Errorf("read generated auth secret %s: %w", name, err)
	}
}

// credentialsFromGenerated reads the password out of the Secret the operator generated.
func credentialsFromGenerated(secret *corev1.Secret, secretName, key string) (credentials, error) {
	password, err := valkey.PasswordFromSecret(secret, key)
	if err != nil {
		return credentials{}, err
	}
	return credentials{
		Password: password, SecretName: secretName, Key: key, Version: secret.ResourceVersion,
	}, nil
}

// readGeneratedAuth reads the Secret another pass has just created.
//
// A client that reads from a cache can still report it missing for a moment after the API server
// refused the Create. That is an error here, which requeues the pass, and not a reason to
// generate a second password.
func readGeneratedAuth(
	ctx context.Context, c client.Client, name types.NamespacedName, secretName, key string,
) (credentials, error) {
	var stored corev1.Secret
	if err := c.Get(ctx, name, &stored); err != nil {
		return credentials{}, fmt.Errorf("read auth secret %s created by another pass: %w", name, err)
	}
	return credentialsFromGenerated(&stored, secretName, key)
}
