// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// certificatePEM is a self signed certificate and its key, which is all resolveTLS has to be able
// to parse. It verifies nothing, so it needs no issuer.
func certificatePEM(t *testing.T) (certificate, key []byte) {
	t.Helper()

	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "cache"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IsCA:         true,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	marshalled, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: marshalled})
}

func tlsInstance(spec valkeyv1alpha1.TLSSpec) instance {
	return instance{
		Name:      "cache",
		Namespace: "data",
		Spec:      valkeyv1alpha1.ValkeyCommonSpec{TLS: spec},
	}
}

func tlsSecret(data map[string][]byte) client.Object {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cache-tls", Namespace: "data"},
		Data:       data,
	}
}

func TestResolveTLS(t *testing.T) {
	certificate, key := certificatePEM(t)

	t.Run("an instance without tls needs nothing", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

		conf, err := resolveTLS(context.Background(), c, tlsInstance(valkeyv1alpha1.TLSSpec{}))
		if err != nil {
			t.Fatalf("resolveTLS() unexpected error: %v", err)
		}
		if conf != nil {
			t.Error("a plain instance was given a tls configuration")
		}
	})

	t.Run("the ca the members were signed with", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(tlsSecret(map[string][]byte{tlsCAKey: certificate})).Build()

		conf, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true}))
		if err != nil {
			t.Fatalf("resolveTLS() unexpected error: %v", err)
		}
		if conf.RootCAs == nil {
			t.Error("the ca was not loaded, so the operator would trust nothing")
		}
		if len(conf.Certificates) != 0 {
			t.Error("a certificate is presented where none is asked for")
		}
	})

	t.Run("a certificate to present under mutual tls", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(tlsSecret(map[string][]byte{
				tlsCAKey:   certificate,
				tlsCertKey: certificate,
				tlsKeyKey:  key,
			})).Build()

		conf, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true}))
		if err != nil {
			t.Fatalf("resolveTLS() unexpected error: %v", err)
		}
		if len(conf.Certificates) != 1 {
			t.Fatalf("got %d certificates, want the one the members ask for", len(conf.Certificates))
		}
	})

	t.Run("a secret without ca.crt falls back to the system roots", func(t *testing.T) {
		// A certificate from a public issuer carries no ca.crt, and an empty pool would trust
		// nothing at all.
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(tlsSecret(map[string][]byte{tlsCertKey: certificate, tlsKeyKey: key})).Build()

		conf, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true}))
		if err != nil {
			t.Fatalf("resolveTLS() unexpected error: %v", err)
		}
		if conf.RootCAs != nil {
			t.Error("an empty pool was built instead of leaving the system roots in place")
		}
	})

	t.Run("a secret that does not exist yet is a wait", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

		_, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true}))
		if !errors.Is(err, errTLSPending) {
			t.Errorf("error = %v, want it reported as not issued yet", err)
		}
	})

	t.Run("mutual tls without a certificate in the secret is a wait", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(tlsSecret(map[string][]byte{tlsCAKey: certificate})).Build()

		_, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true}))
		if !errors.Is(err, errTLSPending) {
			t.Errorf("error = %v, want it reported as not issued yet", err)
		}
	})

	t.Run("something that is not a certificate is a bad spec", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(tlsSecret(map[string][]byte{tlsCAKey: []byte("not a certificate")})).Build()

		_, err := resolveTLS(context.Background(), c,
			tlsInstance(valkeyv1alpha1.TLSSpec{Enabled: true}))
		if !errors.Is(err, errInvalidSpec) {
			t.Errorf("error = %v, want it reported as an invalid spec", err)
		}
	})

	t.Run("a secret the spec names instead of the issued one", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "byo-tls", Namespace: "data"},
				Data:       map[string][]byte{tlsCAKey: certificate},
			}).Build()

		conf, err := resolveTLS(context.Background(), c, tlsInstance(valkeyv1alpha1.TLSSpec{
			Enabled:   true,
			SecretRef: &corev1.LocalObjectReference{Name: "byo-tls"},
		}))
		if err != nil {
			t.Fatalf("resolveTLS() unexpected error: %v", err)
		}
		if conf.RootCAs == nil {
			t.Error("the referenced secret was not read")
		}
	})
}
