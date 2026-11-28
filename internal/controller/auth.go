// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	// TLS is the client side of the instance's transport security, nil when it serves plain.
	// Resolved from a Secret like the password, and carried alongside it because every dial that
	// needs one needs the other.
	TLS *tls.Config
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
		return credentials{Password: password, SecretName: secret.Name, Key: key}, nil
	}

	generatedName := valkey.AuthSecretName(owner.GetName())
	name := types.NamespacedName{Namespace: namespace, Name: generatedName}

	var existing corev1.Secret
	err := c.Get(ctx, name, &existing)
	switch {
	case err == nil:
		password, readErr := valkey.PasswordFromSecret(&existing, key)
		if readErr != nil {
			return credentials{}, readErr
		}
		return credentials{Password: password, SecretName: generatedName, Key: key}, nil

	case apierrors.IsNotFound(err):
		password, genErr := valkey.GeneratePassword()
		if genErr != nil {
			return credentials{}, genErr
		}
		secret := valkey.AuthSecret(owner.GetName(), namespace, key, password, labels)
		// Create rather than apply: two reconciles racing here must not both win and leave two
		// different passwords behind. The loser reads the winner's Secret on its next pass.
		if createErr := apply(ctx, c, scheme, owner, secret); createErr != nil {
			return credentials{}, createErr
		}
		return credentials{Password: password, SecretName: generatedName, Key: key}, nil

	default:
		return credentials{}, fmt.Errorf("read generated auth secret %s: %w", name, err)
	}
}
