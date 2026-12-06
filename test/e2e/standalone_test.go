// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// smallResources keeps a topology of several members inside a CI runner. The memory limit makes
// the operator derive maxmemory.
func smallResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
	}
}

// memberNames lists the pods the status reports.
func memberNames(status valkeyv1alpha1.ValkeyCommonStatus) []string {
	names := make([]string, 0, len(status.Members))
	for _, m := range status.Members {
		names = append(names, m.Name)
	}
	return names
}

var _ = Describe("ValkeyStandalone", Ordered, func() {
	const (
		name       = "std"
		oldVersion = "9.0"
		newVersion = "9.1"
	)
	var (
		ns   string
		pw   string
		data = keys("std", 10)
	)

	// as returns a client for one member of this instance, over TLS with the generated password.
	as := func(pod string) cli {
		return cli{ns: ns, pod: pod, password: pw, tls: true}
	}
	get := func(g Gomega) *valkeyv1alpha1.ValkeyStandalone {
		var vs valkeyv1alpha1.ValkeyStandalone
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &vs)).To(Succeed())
		return &vs
	}
	waitReady := func(version string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			vs := get(g)
			g.Expect(ready(vs.Status.Conditions, vs.Generation)).To(BeTrue(), "Ready condition: %s", readyState(vs.Status.Conditions))
			g.Expect(vs.Status.Primary).NotTo(BeEmpty())
			g.Expect(vs.Status.ReadyReplicas).To(BeEquivalentTo(1))
			g.Expect(vs.Status.Members).To(HaveLen(2))
			for _, m := range vs.Status.Members {
				g.Expect(m.Ready).To(BeTrue(), "member %s", m.Name)
				g.Expect(m.Version).To(HavePrefix(version), "member %s", m.Name)
			}
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())
	}
	primary := func() string {
		GinkgoHelper()
		var p string
		Eventually(func(g Gomega) {
			p = get(g).Status.Primary
			g.Expect(p).NotTo(BeEmpty())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())
		return p
	}
	replica := func(primary string) string {
		GinkgoHelper()
		var r string
		Eventually(func(g Gomega) {
			for _, n := range memberNames(get(g).Status.ValkeyCommonStatus) {
				if n != primary {
					r = n
				}
			}
			g.Expect(r).NotTo(BeEmpty())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())
		return r
	}

	BeforeAll(func() {
		ns = newNamespace("e2e-standalone")
		issuer := newTLSIssuer(ns)

		create(&valkeyv1alpha1.ValkeyStandalone{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
					Version:   oldVersion,
					Resources: smallResources(),
					Persistence: valkeyv1alpha1.PersistenceSpec{
						Enabled:    true,
						Size:       ptr.To(resource.MustParse("1Gi")),
						AppendOnly: true,
					},
					Auth: valkeyv1alpha1.AuthSpec{Enabled: true},
					TLS:  valkeyv1alpha1.TLSSpec{Enabled: true, IssuerRef: issuer},
				},
				Replicas: 1,
			},
		})
		pw = password(ns, name)
	})

	It("becomes ready with TLS and auth", func() {
		waitReady(oldVersion)

		vs := &valkeyv1alpha1.ValkeyStandalone{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, vs)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(vs.Status.Conditions, valkeyv1alpha1.ConditionTLSReady)).To(BeTrue())
		Expect(vs.Status.AuthSecretName).To(Equal(valkey.AuthSecretName(name)))
		Expect(vs.Status.Persistent).To(BeTrue())
	})

	It("rejects a client without the password", func() {
		anonymous := cli{ns: ns, pod: primary(), tls: true}
		Expect(anonymous.ping()).To(BeFalse())
		Expect(as(primary()).ping()).To(BeTrue())
	})

	It("writes on the primary and reads from the replica", func() {
		p := primary()
		writeKeys(as(p), data)
		expectKeys(as(replica(p)), data)
	})

	It("fails over when the primary pod is deleted", func() {
		old := primary()
		deletePodNow(ns, old)

		Eventually(func(g Gomega) {
			g.Expect(get(g).Status.Primary).To(And(Not(BeEmpty()), Not(Equal(old))))
		}).WithTimeout(failoverWait).WithPolling(pollInterval).Should(Succeed())

		waitReady(oldVersion)
		expectKeys(as(primary()), data)
	})

	It("upgrades the version one member at a time with the data intact", func() {
		Eventually(func(g Gomega) {
			vs := get(g)
			vs.Spec.Version = newVersion
			g.Expect(k8s.Update(ctx, vs)).To(Succeed())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

		waitReady(newVersion)
		Eventually(func(g Gomega) {
			g.Expect(meta.IsStatusConditionTrue(get(g).Status.Conditions, valkeyv1alpha1.ConditionUpgradeComplete)).To(BeTrue())
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())

		p := primary()
		expectKeys(as(p), data)
		expectKeys(as(replica(p)), data)
		writeKeys(as(p), keys("after-upgrade", 3))
	})
})
