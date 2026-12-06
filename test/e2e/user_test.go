// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var _ = Describe("ValkeyUser", Ordered, func() {
	const (
		target   = "acl"
		userName = "orders-user"
		username = "orders"
	)
	var (
		ns   string
		user *valkeyv1alpha1.ValkeyUser
		pod  = valkey.PodName(valkey.MembersName(target), 0)
	)

	BeforeAll(func() {
		ns = newNamespace("e2e-user")

		create(&valkeyv1alpha1.ValkeyStandalone{
			ObjectMeta: metav1.ObjectMeta{Name: target, Namespace: ns},
			Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
					Version:   "9.1",
					Resources: smallResources(),
					Auth:      valkeyv1alpha1.AuthSpec{Enabled: true},
				},
				Replicas: 0,
			},
		})
		Eventually(func(g Gomega) {
			var vs valkeyv1alpha1.ValkeyStandalone
			g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: target}, &vs)).To(Succeed())
			g.Expect(ready(vs.Status.Conditions, vs.Generation)).To(BeTrue(), "Ready condition: %s", readyState(vs.Status.Conditions))
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())

		user = &valkeyv1alpha1.ValkeyUser{
			ObjectMeta: metav1.ObjectMeta{Name: userName, Namespace: ns},
			Spec: valkeyv1alpha1.ValkeyUserSpec{
				TargetRef: valkeyv1alpha1.TargetReference{Kind: valkeyv1alpha1.TargetStandalone, Name: target},
				Username:  username,
				Enabled:   true,
				ACL: valkeyv1alpha1.ACLSpec{
					KeyPatterns: []string{"orders:*"},
					// PING sits in @fast and @connection, not in @read or @write, and the
					// specs use it to probe the login.
					CommandRules: []string{"+@read", "+@write", "+ping"},
				},
			},
		}
		create(user)
	})

	It("creates the account with a generated password", func() {
		Eventually(func(g Gomega) {
			var vu valkeyv1alpha1.ValkeyUser
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(user), &vu)).To(Succeed())
			g.Expect(ready(vu.Status.Conditions, vu.Generation)).To(BeTrue(), "Ready condition: %s", readyState(vu.Status.Conditions))
			g.Expect(vu.Status.AppliedToMembers).To(BeEquivalentTo(1))
			g.Expect(vu.Status.PasswordSecretName).To(Equal(valkey.UserSecretName(user)))
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())
	})

	It("logs in with the generated password and enforces the key pattern", func() {
		var secret corev1.Secret
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: valkey.UserSecretName(user)}, &secret)).To(Succeed())
		pw := string(secret.Data["password"])
		Expect(pw).NotTo(BeEmpty())

		as := cli{ns: ns, pod: pod, user: username, password: pw}
		Eventually(as.ping).WithTimeout(shortWait).WithPolling(pollInterval).Should(BeTrue())

		Expect(as.set("orders:1", "paid")).To(Succeed())
		Expect(as.get("orders:1")).To(Equal("paid"))

		out, _ := as.run("SET", "other:1", "x")
		Expect(out).To(ContainSubstring("NOPERM"), "a key outside the pattern")

		wrong := cli{ns: ns, pod: pod, user: username, password: pw + "x"}
		Expect(wrong.ping()).To(BeFalse(), "a wrong password")
	})

	It("removes the account when the ValkeyUser is deleted", func() {
		var secret corev1.Secret
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: valkey.UserSecretName(user)}, &secret)).To(Succeed())
		as := cli{ns: ns, pod: pod, user: username, password: string(secret.Data["password"])}
		Expect(as.ping()).To(BeTrue())

		Expect(k8s.Delete(ctx, user)).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8s.Get(ctx, client.ObjectKeyFromObject(user), &valkeyv1alpha1.ValkeyUser{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ValkeyUser is gone, finalizer done")
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

		Eventually(as.ping).WithTimeout(shortWait).WithPolling(pollInterval).Should(BeFalse())
	})
})
