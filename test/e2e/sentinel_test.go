// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var _ = Describe("ValkeySentinel", Ordered, func() {
	const (
		name     = "sen"
		replicas = 3
		sentinel = 3
	)
	var (
		ns   string
		pw   string
		data = keys("sen", 10)
	)

	as := func(pod string) cli {
		return cli{ns: ns, pod: pod, password: pw, tls: true}
	}
	get := func(g Gomega) *valkeyv1alpha1.ValkeySentinel {
		var vs valkeyv1alpha1.ValkeySentinel
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &vs)).To(Succeed())
		return &vs
	}
	waitReady := func() {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			vs := get(g)
			g.Expect(ready(vs.Status.Conditions, vs.Generation)).To(BeTrue(), "Ready condition: %s", readyState(vs.Status.Conditions))
			g.Expect(vs.Status.Primary).NotTo(BeEmpty())
			g.Expect(vs.Status.QuorumReachable).To(BeTrue())
			g.Expect(vs.Status.ReadySentinels).To(BeEquivalentTo(sentinel))
			g.Expect(vs.Status.ReadyReplicas).To(BeEquivalentTo(replicas - 1))
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())
	}

	BeforeAll(func() {
		ns = newNamespace("e2e-sentinel")
		issuer := newTLSIssuer(ns)

		create(&valkeyv1alpha1.ValkeySentinel{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: valkeyv1alpha1.ValkeySentinelSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
					Version:   "9.1",
					Resources: smallResources(),
					Persistence: valkeyv1alpha1.PersistenceSpec{
						Enabled:    true,
						Size:       sizeOf("1Gi"),
						AppendOnly: true,
					},
					Auth: valkeyv1alpha1.AuthSpec{Enabled: true},
					TLS:  valkeyv1alpha1.TLSSpec{Enabled: true, IssuerRef: issuer},
				},
				Replicas: replicas,
				Sentinel: valkeyv1alpha1.SentinelSpec{
					Replicas: sentinel,
					Quorum:   2,
					// A short detection time keeps the failover spec short. The sentinels
					// declare a silent primary down after this long.
					DownAfterMilliseconds:       2000,
					FailoverTimeoutMilliseconds: 20000,
					Resources:                   smallResources(),
				},
			},
		})
		pw = password(ns, name)
	})

	It("reaches a sentinel quorum with one primary", func() {
		waitReady()

		vs := &valkeyv1alpha1.ValkeySentinel{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, vs)).To(Succeed())
		Expect(vs.Status.SentinelPrimaryAddress).NotTo(BeEmpty())
		Expect(vs.Status.Members).To(HaveLen(replicas))
	})

	It("requires the password", func() {
		Expect(cli{ns: ns, pod: valkey.PodName(name, 0), tls: true}.ping()).To(BeFalse())
		Expect(as(valkey.PodName(name, 0)).ping()).To(BeTrue())
	})

	It("replicates writes to every member", func() {
		var primary string
		Eventually(func(g Gomega) {
			primary = get(g).Status.Primary
			g.Expect(primary).NotTo(BeEmpty())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

		writeKeys(as(primary), data)
		for i := range int32(replicas) {
			expectKeys(as(valkey.PodName(name, i)), data)
		}
	})

	It("fails over when the primary pod is deleted", func() {
		old := get(NewWithT(GinkgoT())).Status.Primary
		deletePodNow(ns, old)

		Eventually(func(g Gomega) {
			g.Expect(get(g).Status.Primary).To(And(Not(BeEmpty()), Not(Equal(old))))
		}).WithTimeout(failoverWait).WithPolling(pollInterval).Should(Succeed())

		waitReady()
		Eventually(func(g Gomega) {
			g.Expect(get(g).Status.LastFailoverTime).NotTo(BeNil())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

		expectKeys(as(get(NewWithT(GinkgoT())).Status.Primary), data)
	})
})
