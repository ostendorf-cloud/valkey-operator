// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// Waits are generous on purpose. A CI runner pulls the Valkey images on first use and schedules
// several members onto one node. A wait that ends early never fails a spec, only a wait that runs
// out does.
const (
	pollInterval = 3 * time.Second
	shortWait    = 2 * time.Minute
	readyWait    = 8 * time.Minute
	failoverWait = 5 * time.Minute

	containerValkey = "valkey"

	// caIssuer is the name of the cert-manager Issuer newTLSIssuer creates.
	caIssuer = "e2e-ca"
)

// helm runs the helm binary pinned by mise against the current kube context.
func helm(args ...string) {
	GinkgoHelper()
	cmd := exec.Command("helm", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	GinkgoWriter.Printf("helm %s\n%s\n", strings.Join(args, " "), out.String())
	Expect(err).NotTo(HaveOccurred(), "helm %s", strings.Join(args, " "))
}

// newNamespace creates a namespace for one scenario and removes it afterwards.
func newNamespace(name string) string {
	GinkgoHelper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8s.Create(ctx, ns)).To(Succeed())
	currentNamespace = name
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(k8s.Delete(ctx, ns))).To(Succeed())
	})
	return name
}

// newTLSIssuer creates a cert-manager CA chain in ns and returns the Issuer reference a spec
// uses. A self signed Issuer signs a CA certificate, and an Issuer backed by that CA signs the
// member certificates, so the issued Secret carries a ca.crt the clients can verify against.
func newTLSIssuer(ns string) *valkeyv1alpha1.IssuerReference {
	GinkgoHelper()
	selfSigned := &cmapi.Issuer{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-selfsigned", Namespace: ns},
		Spec:       cmapi.IssuerSpec{IssuerConfig: cmapi.IssuerConfig{SelfSigned: &cmapi.SelfSignedIssuer{}}},
	}
	Expect(k8s.Create(ctx, selfSigned)).To(Succeed())

	ca := &cmapi.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-ca", Namespace: ns},
		Spec: cmapi.CertificateSpec{
			IsCA:       true,
			CommonName: "e2e-ca",
			SecretName: "e2e-ca",
			IssuerRef:  cmmeta.IssuerReference{Name: selfSigned.Name, Kind: "Issuer", Group: "cert-manager.io"},
		},
	}
	Expect(k8s.Create(ctx, ca)).To(Succeed())

	Eventually(func(g Gomega) {
		var secret corev1.Secret
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: "e2e-ca"}, &secret)).To(Succeed())
		g.Expect(secret.Data).To(HaveKey("tls.crt"))
	}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

	caBacked := &cmapi.Issuer{
		ObjectMeta: metav1.ObjectMeta{Name: caIssuer, Namespace: ns},
		Spec:       cmapi.IssuerSpec{IssuerConfig: cmapi.IssuerConfig{CA: &cmapi.CAIssuer{SecretName: "e2e-ca"}}},
	}
	Expect(k8s.Create(ctx, caBacked)).To(Succeed())

	return &valkeyv1alpha1.IssuerReference{Name: caIssuer, Kind: "Issuer"}
}

// password reads the generated password of an instance from its auth Secret.
func password(ns, instance string) string {
	GinkgoHelper()
	var secret corev1.Secret
	Eventually(func(g Gomega) {
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: valkey.AuthSecretName(instance)}, &secret)).To(Succeed())
		g.Expect(secret.Data["password"]).NotTo(BeEmpty())
	}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())
	return string(secret.Data["password"])
}

// cli is one way of talking to a member: valkey-cli inside the pod, so the traffic never leaves
// the cluster and the test needs no port forward.
type cli struct {
	ns       string
	pod      string
	user     string
	password string
	tls      bool
	cluster  bool
}

// run executes one command and returns stdout and stderr together, trimmed. The password goes in
// through the environment, never on the command line, and the command is not logged.
func (c cli) run(args ...string) (string, error) {
	cmd := []string{"env"}
	if c.password != "" {
		cmd = append(cmd, "VALKEYCLI_AUTH="+c.password)
	}
	cmd = append(cmd, "valkey-cli", "--no-auth-warning")
	if c.user != "" {
		cmd = append(cmd, "--user", c.user)
	}
	if c.tls {
		cmd = append(cmd, "--tls", "--cacert", valkey.TLSDir+"/ca.crt", "-p", strconv.Itoa(valkey.PortClientTLS))
	}
	if c.cluster {
		cmd = append(cmd, "-c")
	}
	cmd = append(cmd, args...)
	return podExec(c.ns, c.pod, containerValkey, cmd)
}

// last returns the final non empty line of a reply. A cluster client prints the redirect it
// followed before the reply, and the reply is what a spec compares.
func last(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// set writes one key and expects OK.
func (c cli) set(key, value string) error {
	out, err := c.run("SET", key, value)
	if err != nil {
		return err
	}
	if last(out) != "OK" {
		return fmt.Errorf("SET %s: %q", key, out)
	}
	return nil
}

// get reads one key.
func (c cli) get(key string) (string, error) {
	out, err := c.run("GET", key)
	if err != nil {
		return "", err
	}
	return last(out), nil
}

// ping reports whether the member answers PONG to this identity.
func (c cli) ping() bool {
	out, err := c.run("PING")
	return err == nil && last(out) == "PONG"
}

// podExec runs a command in a container through kubectl and returns its combined output. The
// client-go exec transport needs a websocket module that go.mod does not carry, so the pinned
// kubectl does it. The error never holds the command line, because that line holds the password.
// The password is visible in the runner's process list while kubectl runs, which is acceptable for
// the throwaway cluster.
func podExec(ns, pod, container string, command []string) (string, error) {
	args := append([]string{"exec", "--namespace", ns, pod, "--container", container, "--"}, command...)
	cmd := exec.Command("kubectl", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(out.String()), fmt.Errorf("exec in %s/%s: %w", ns, pod, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// ready reports whether the Ready condition is true for the current generation. A condition
// observed for an older generation says nothing about the spec the test just wrote.
func ready(conditions []metav1.Condition, generation int64) bool {
	cond := meta.FindStatusCondition(conditions, valkeyv1alpha1.ConditionReady)
	return cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration >= generation
}

// readyState renders the Ready condition for a failure message, so a timeout names the reason the
// operator gave instead of only a false.
func readyState(conditions []metav1.Condition) string {
	cond := meta.FindStatusCondition(conditions, valkeyv1alpha1.ConditionReady)
	if cond == nil {
		return "not set"
	}
	return fmt.Sprintf("%s reason=%s generation=%d message=%q", cond.Status, cond.Reason, cond.ObservedGeneration, cond.Message)
}

// create creates the object and fails the spec when it already exists, so a stale object from an
// earlier run never passes as a fresh one.
func create(obj client.Object) {
	GinkgoHelper()
	err := k8s.Create(ctx, obj)
	Expect(apierrors.IsAlreadyExists(err)).To(BeFalse(), "%s already exists", obj.GetName())
	Expect(err).NotTo(HaveOccurred())
}

// sizeOf parses a volume size for a spec.
func sizeOf(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

// keys returns n key names under a prefix. Ten or more spread over every slot range of a three
// shard cluster.
func keys(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s:%d", prefix, i)
	}
	return out
}

// writeKeys stores every key with a value derived from it.
func writeKeys(c cli, ks []string) {
	GinkgoHelper()
	for _, k := range ks {
		Eventually(func() error { return c.set(k, "v-"+k) }).
			WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed(), "write %s", k)
	}
}

// expectKeys reads every key and expects the value writeKeys stored.
func expectKeys(c cli, ks []string) {
	GinkgoHelper()
	for _, k := range ks {
		Eventually(func() (string, error) { return c.get(k) }).
			WithTimeout(shortWait).WithPolling(pollInterval).Should(Equal("v-"+k), "read %s", k)
	}
}

// deletePodNow removes a pod without a grace period, which is what a crashed node looks like to
// the topology.
func deletePodNow(ns, name string) {
	GinkgoHelper()
	zero := int64(0)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	Expect(k8s.Delete(ctx, pod, &client.DeleteOptions{GracePeriodSeconds: &zero})).To(Succeed())
}
