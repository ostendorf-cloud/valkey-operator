// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// memberPort is the port anything that speaks to a member uses: the operator for its commands, a
// replica for its primary, a sentinel for the group it monitors, a backup job for its dump.
//
// One rule for all of them on purpose. TLS on means every one of those connections is TLS, because
// the members carry tls-replication and so do the sentinels, and a TLS connection to the plain
// port produces nothing but a handshake that never completes. Three rules for three callers is
// what produced exactly that, in three places, each looking like a different bug.
func memberPort(spec valkeyv1alpha1.TLSSpec) int {
	if spec.Enabled {
		return valkey.PortClientTLS
	}
	return valkey.PortClient
}

// tlsSecretName is the Secret holding an instance's certificate: the one it brought, or the one
// cert-manager was asked to write.
func tlsSecretName(in instance) string {
	if in.Spec.TLS.SecretRef != nil {
		return in.Spec.TLS.SecretRef.Name
	}
	return valkey.TLSSecretName(in.Name)
}

// tlsPending turns a certificate that does not exist yet into another pass, and anything else into
// the failure it is.
//
// A missing certificate is not a broken instance: the issuer has not finished, the members mount
// the same Secret and cannot be up either, and reporting it as an error would bury the condition
// that says what is actually being waited for.
func tlsPending(err error, conditions *[]metav1.Condition, generation int64) (ctrl.Result, error) {
	if errors.Is(err, errTLSPending) {
		setReady(conditions, generation, false, ReasonProgressing, err.Error())
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}
	return ctrl.Result{}, err
}

// Keys in a kubernetes.io/tls Secret.
const (
	tlsCertKey = "tls.crt"
	tlsKeyKey  = "tls.key"
	tlsCAKey   = "ca.crt"
)

// resolveTLS builds the client side of an instance's transport security, nil when it serves plain.
//
// The operator is a client of its members like any other, so it needs the CA that signed them, and
// where they demand a certificate it needs one to present. It presents the instance's own: the
// certificate cert-manager issues carries the client auth usage already, because a replica is a
// client of its primary and a cluster node is a client of every peer over the bus.
func resolveTLS(ctx context.Context, c client.Client, in instance) (*tls.Config, error) {
	if !in.Spec.TLS.Enabled {
		return nil, nil
	}

	key := client.ObjectKey{Namespace: in.Namespace, Name: tlsSecretName(in)}

	var secret corev1.Secret
	if err := c.Get(ctx, key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			// cert-manager has not issued yet, or the referenced Secret does not exist. Both are
			// a wait rather than a broken instance, and the members cannot be up either.
			return nil, fmt.Errorf("%w: tls secret %s", errTLSPending, key)
		}
		return nil, fmt.Errorf("get tls secret %s: %w", key, err)
	}

	conf := &tls.Config{MinVersion: tls.VersionTLS12}

	// A Secret from a public CA carries no ca.crt, and then the system roots are the right
	// answer rather than an empty pool that trusts nothing.
	if ca := secret.Data[tlsCAKey]; len(ca) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("%w: %s in %s is not a certificate", errInvalidSpec, tlsCAKey, key)
		}
		conf.RootCAs = pool
	}

	if !in.Spec.TLS.RequireClientCerts {
		return conf, nil
	}

	cert, certOK := secret.Data[tlsCertKey]
	private, keyOK := secret.Data[tlsKeyKey]
	if !certOK || !keyOK {
		return nil, fmt.Errorf("%w: %s holds no %s and %s to present",
			errTLSPending, key, tlsCertKey, tlsKeyKey)
	}

	pair, err := tls.X509KeyPair(cert, private)
	if err != nil {
		return nil, fmt.Errorf("%w: client certificate in %s: %w", errInvalidSpec, key, err)
	}
	conf.Certificates = []tls.Certificate{pair}

	return conf, nil
}
