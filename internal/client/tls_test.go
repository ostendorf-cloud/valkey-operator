// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"
)

// testCA is a throwaway certificate authority that signs server certificates for the tests below.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "valkey-operator test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// serverCert issues a server certificate valid for the given DNS names and IP addresses.
func (ca *testCA) serverCert(t *testing.T, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "valkey"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create server certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serveTLS starts a listener that only completes the TLS handshake and reports its outcome. It
// speaks no Valkey protocol, so a client that accepts the certificate still fails afterwards,
// which the tests below do not look at.
func serveTLS(t *testing.T, cert tls.Certificate) (port int, handshake <-chan error) {
	t.Helper()

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result <- conn.(*tls.Conn).HandshakeContext(ctx)
	}()

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address is %T, want *net.TCPAddr", listener.Addr())
	}
	return tcpAddr.Port, result
}

func TestVerifyingTLSKeepsVerificationOn(t *testing.T) {
	ca := newTestCA(t)
	given := &tls.Config{RootCAs: ca.pool}

	got := verifyingTLS("cache-0.cache-headless.data.svc.cluster.local", given)

	if got == nil {
		t.Fatal("verifyingTLS() = nil for a config")
	}
	if !got.RootCAs.Equal(ca.pool) {
		t.Error("RootCAs is not the CA the caller gave")
	}
	if want := "cache-0.cache-headless.data.svc.cluster.local"; got.ServerName != want {
		t.Errorf("ServerName = %q, want %q", got.ServerName, want)
	}
	if got.MinVersion < tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want at least TLS 1.2 (%#x)", got.MinVersion, tls.VersionTLS12)
	}
	if got.InsecureSkipVerify {
		t.Error("InsecureSkipVerify is set, the server certificate would not be verified")
	}
	if given.ServerName != "" || given.MinVersion != 0 {
		t.Error("verifyingTLS() changed the caller's config")
	}
}

func TestVerifyingTLSKeepsWhatTheCallerSet(t *testing.T) {
	given := &tls.Config{ServerName: "valkey.internal", MinVersion: tls.VersionTLS13}

	got := verifyingTLS("cache-0.data.svc", given)

	if got.ServerName != "valkey.internal" {
		t.Errorf("ServerName = %q, want the one the caller set", got.ServerName)
	}
	if got.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion = %#x, want the stricter one the caller set", got.MinVersion)
	}
}

func TestVerifyingTLSRaisesAnOldMinimumVersion(t *testing.T) {
	given := &tls.Config{}
	given.MinVersion = oldVersion()

	got := verifyingTLS("cache-0.data.svc", given)

	if got.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want TLS 1.2 (%#x)", got.MinVersion, tls.VersionTLS12)
	}
}

// oldVersion is a protocol version below the floor, held in a function so the lint rule for a low
// minimum does not read the deliberate input as a mistake.
func oldVersion() uint16 { return tls.VersionTLS10 }

func TestVerifyingTLSClearsASkipVerifyTheCallerSet(t *testing.T) {
	given := &tls.Config{InsecureSkipVerify: true} //nolint:gosec // the input under test, the code must clear it

	got := verifyingTLS("cache-0.data.svc", given)

	if got.InsecureSkipVerify {
		t.Error("InsecureSkipVerify is set on the dial config")
	}
	if !given.InsecureSkipVerify {
		t.Error("verifyingTLS() changed the caller's config")
	}
}

func TestVerifyingTLSLeavesAPlainMemberPlain(t *testing.T) {
	if got := verifyingTLS("cache-0.data.svc", nil); got != nil {
		t.Errorf("verifyingTLS(nil) = %v, want nil", got)
	}
}

// The tests below dial a real listener, so they pin what the config above is for: a certificate
// the given CA did not sign, or one issued for another name, is refused.
func TestNewRefusesAServerCertificateTheCADidNotSign(t *testing.T) {
	trusted := newTestCA(t)
	stranger := newTestCA(t)
	port, handshake := serveTLS(t, stranger.serverCert(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))

	_, err := New(Options{
		Host:    "127.0.0.1",
		Port:    port,
		TLS:     &tls.Config{RootCAs: trusted.pool},
		Timeout: 2 * time.Second,
	})

	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Errorf("New() error = %v, want an unknown authority error", err)
	}
	if serverErr := <-handshake; serverErr == nil {
		t.Error("the server handshake completed, the client accepted an untrusted certificate")
	}
}

func TestNewRefusesAnUntrustedCertificateDespiteASkipVerifyRequest(t *testing.T) {
	trusted := newTestCA(t)
	stranger := newTestCA(t)
	port, handshake := serveTLS(t, stranger.serverCert(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))

	_, err := New(Options{
		Host:    "127.0.0.1",
		Port:    port,
		TLS:     &tls.Config{RootCAs: trusted.pool, InsecureSkipVerify: true}, //nolint:gosec // the input under test
		Timeout: 2 * time.Second,
	})

	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Errorf("New() error = %v, want an unknown authority error", err)
	}
	if serverErr := <-handshake; serverErr == nil {
		t.Error("the server handshake completed, a caller supplied skip verify was honoured")
	}
}

func TestNewRefusesAServerCertificateForAnotherName(t *testing.T) {
	ca := newTestCA(t)
	port, handshake := serveTLS(t, ca.serverCert(t, []string{"other.example"}, nil))

	_, err := New(Options{
		Host:    "127.0.0.1",
		Port:    port,
		TLS:     &tls.Config{RootCAs: ca.pool},
		Timeout: 2 * time.Second,
	})

	var wrongName x509.HostnameError
	if !errors.As(err, &wrongName) {
		t.Errorf("New() error = %v, want a hostname error", err)
	}
	if serverErr := <-handshake; serverErr == nil {
		t.Error("the server handshake completed, the client accepted a certificate for another name")
	}
}

func TestNewAcceptsAServerCertificateTheCASigned(t *testing.T) {
	// The control for the two refusals above: the same listener shape with a certificate that
	// matches finishes the handshake, so those errors come from the check and not from the setup.
	ca := newTestCA(t)
	port, handshake := serveTLS(t, ca.serverCert(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))

	// The listener speaks no Valkey protocol, so New fails after the handshake. Only the
	// handshake is looked at.
	_, _ = New(Options{
		Host:    "127.0.0.1",
		Port:    port,
		TLS:     &tls.Config{RootCAs: ca.pool},
		Timeout: 2 * time.Second,
	})

	if serverErr := <-handshake; serverErr != nil {
		t.Errorf("the server handshake failed for a trusted certificate: %v", serverErr)
	}
}
