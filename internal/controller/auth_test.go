// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// authScheme knows the owner kind and the core kinds, and nothing a suite registered into the
// global scheme, so these tests do not depend on what ran before them.
func authScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("register core kinds: %v", err)
	}
	if err := valkeyv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register valkey kinds: %v", err)
	}
	return scheme
}

func authOwner() *valkeyv1alpha1.ValkeyStandalone {
	return &valkeyv1alpha1.ValkeyStandalone{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "data", UID: "owner-uid"},
	}
}

func storedPassword(t *testing.T, c client.Client) string {
	t.Helper()

	var secret corev1.Secret
	key := client.ObjectKey{Namespace: "data", Name: valkey.AuthSecretName("cache")}
	if err := c.Get(context.Background(), key, &secret); err != nil {
		t.Fatalf("read the generated secret: %v", err)
	}
	password, err := valkey.PasswordFromSecret(&secret, "password")
	if err != nil {
		t.Fatalf("read the password: %v", err)
	}
	return password
}

func TestResolveAuth(t *testing.T) {
	t.Parallel()

	enabled := valkeyv1alpha1.AuthSpec{Enabled: true}

	t.Run("authentication off needs no secret", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		creds, err := resolveAuth(context.Background(), c, scheme, authOwner(), valkeyv1alpha1.AuthSpec{}, nil)
		if err != nil {
			t.Fatalf("resolveAuth() unexpected error: %v", err)
		}
		if creds.Password != "" || creds.SecretName != "" {
			t.Error("resolveAuth() returned credentials with authentication off")
		}
	})

	t.Run("a generated secret is created once and then only read", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		first, err := resolveAuth(context.Background(), c, scheme, authOwner(), enabled, nil)
		if err != nil {
			t.Fatalf("first resolveAuth() unexpected error: %v", err)
		}
		if first.Password == "" {
			t.Fatal("first resolveAuth() returned no password")
		}

		second, err := resolveAuth(context.Background(), c, scheme, authOwner(), enabled, nil)
		if err != nil {
			t.Fatalf("second resolveAuth() unexpected error: %v", err)
		}
		if second.Password != first.Password {
			t.Error("a second pass returned a different password")
		}
		if second.SecretName != valkey.AuthSecretName("cache") {
			t.Errorf("SecretName = %q, want %q", second.SecretName, valkey.AuthSecretName("cache"))
		}
	})

	t.Run("a referenced secret is read and never written", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: "data"},
			Data:       map[string][]byte{"password": []byte("from-the-user")},
		}).Build()

		spec := valkeyv1alpha1.AuthSpec{Enabled: true, SecretRef: &corev1.LocalObjectReference{Name: "mine"}}
		creds, err := resolveAuth(context.Background(), c, scheme, authOwner(), spec, nil)
		if err != nil {
			t.Fatalf("resolveAuth() unexpected error: %v", err)
		}
		if creds.Password != "from-the-user" {
			t.Error("resolveAuth() did not return the referenced password")
		}

		var generated corev1.Secret
		key := client.ObjectKey{Namespace: "data", Name: valkey.AuthSecretName("cache")}
		if err := c.Get(context.Background(), key, &generated); !apierrors.IsNotFound(err) {
			t.Errorf("a generated secret exists next to a referenced one: %v", err)
		}
	})

	t.Run("a referenced secret that does not exist is an error", func(t *testing.T) {
		t.Parallel()

		scheme := authScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		spec := valkeyv1alpha1.AuthSpec{Enabled: true, SecretRef: &corev1.LocalObjectReference{Name: "missing"}}
		_, err := resolveAuth(context.Background(), c, scheme, authOwner(), spec, nil)
		if !apierrors.IsNotFound(err) {
			t.Errorf("resolveAuth() error = %v, want a wrapped not found", err)
		}
	})
}

// TestResolveAuthConcurrentFirstPass is the race of two reconciles of one new instance.
//
// Both read "no secret yet" before either writes, which the barrier forces to happen every time
// rather than now and then. The old behaviour applied the secret with ForceOwnership, so both
// writes won and the one that landed second replaced the password the first caller had already
// handed to its members. With Create exactly one wins and the other reads what was stored.
func TestResolveAuthConcurrentFirstPass(t *testing.T) {
	t.Parallel()

	scheme := authScheme(t)
	base := fake.NewClientBuilder().WithScheme(scheme).Build()

	const callers = 2
	var (
		arrived sync.WaitGroup
		release = make(chan struct{})
		once    sync.Once
	)
	arrived.Add(callers)

	// Every caller that finds no Secret waits until all of them have found none. A later read,
	// which sees the stored Secret, is not held.
	racing := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if !apierrors.IsNotFound(err) {
				return err
			}
			arrived.Done()
			select {
			case <-release:
			case <-time.After(10 * time.Second):
				return errors.New("the other caller never arrived")
			}
			return err
		},
	})

	go func() {
		arrived.Wait()
		once.Do(func() { close(release) })
	}()

	type result struct {
		password string
		err      error
	}
	results := make(chan result, callers)
	for range callers {
		go func() {
			creds, err := resolveAuth(
				context.Background(), racing, scheme, authOwner(),
				valkeyv1alpha1.AuthSpec{Enabled: true}, nil,
			)
			results <- result{password: creds.Password, err: err}
		}()
	}

	var passwords []string
	for range callers {
		got := <-results
		if got.err != nil {
			t.Fatalf("resolveAuth() unexpected error: %v", got.err)
		}
		passwords = append(passwords, got.password)
	}

	if passwords[0] != passwords[1] {
		t.Error("two concurrent passes returned different passwords")
	}
	if stored := storedPassword(t, base); passwords[0] != stored {
		t.Error("the password a pass returned is not the one that was stored")
	}
}
