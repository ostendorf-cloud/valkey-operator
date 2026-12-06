// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// totalSlots is the number of hash slots a cluster has.
const totalSlots = 16384

var _ = Describe("ValkeyCluster", Ordered, func() {
	const (
		name             = "clu"
		replicasPerShard = 1
	)
	var (
		ns   string
		pw   string
		data = keys("clu", 40)
	)

	// as returns a cluster aware client on the first member of a shard.
	as := func(shard int32) cli {
		return cli{
			ns: ns, pod: valkey.PodName(valkey.ShardName(name, shard), 0),
			password: pw, tls: true, cluster: true,
		}
	}
	get := func(g Gomega) *valkeyv1alpha1.ValkeyCluster {
		var vc valkeyv1alpha1.ValkeyCluster
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &vc)).To(Succeed())
		return &vc
	}
	waitReady := func(shards int) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			vc := get(g)
			g.Expect(ready(vc.Status.Conditions, vc.Generation)).To(BeTrue(), "Ready condition: %s", readyState(vc.Status.Conditions))
			g.Expect(vc.Status.ReshardInProgress).To(BeFalse())
			g.Expect(vc.Status.SlotsAssigned).To(BeEquivalentTo(totalSlots))
			g.Expect(vc.Status.Shards).To(HaveLen(shards))
			for _, s := range vc.Status.Shards {
				g.Expect(s.Primary).NotTo(BeEmpty(), "shard %d", s.Index)
				g.Expect(s.Slots).NotTo(BeEmpty(), "shard %d holds no slots", s.Index)
				g.Expect(s.ReadyReplicas).To(BeEquivalentTo(replicasPerShard), "shard %d", s.Index)
			}
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())
	}
	// expectClusterOK asks a member, not the status, because the members are the source of truth.
	expectClusterOK := func(shard int32, shards int) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			info, err := as(shard).run("CLUSTER", "INFO")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(info).To(ContainSubstring("cluster_state:ok"))
			g.Expect(info).To(ContainSubstring("cluster_slots_assigned:16384"))
			g.Expect(info).To(ContainSubstring("cluster_slots_ok:16384"))

			nodes, err := as(shard).run("CLUSTER", "NODES")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.Count(nodes, "master")).To(Equal(shards), "primaries in CLUSTER NODES")
		}).WithTimeout(readyWait).WithPolling(pollInterval).Should(Succeed())
	}

	BeforeAll(func() {
		ns = newNamespace("e2e-cluster")
		issuer := newTLSIssuer(ns)

		create(&valkeyv1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: valkeyv1alpha1.ValkeyClusterSpec{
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
				Shards:           3,
				ReplicasPerShard: replicasPerShard,
				ReshardPolicy:    valkeyv1alpha1.ReshardAutomatic,
			},
		})
		pw = password(ns, name)
	})

	It("covers every slot with TLS and auth", func() {
		waitReady(3)
		expectClusterOK(0, 3)
		Expect(cli{ns: ns, pod: as(0).pod, tls: true}.ping()).To(BeFalse(), "a client without the password")
	})

	It("writes and reads across slots from different members", func() {
		writeKeys(as(0), data)
		expectKeys(as(2), data)
		expectKeys(as(1), data)
	})

	It("scales out by one shard and keeps the data", func() {
		Eventually(func(g Gomega) {
			vc := get(g)
			vc.Spec.Shards = 4
			g.Expect(k8s.Update(ctx, vc)).To(Succeed())
		}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())

		waitReady(4)
		expectClusterOK(0, 4)
		expectKeys(as(3), data)
		expectKeys(as(0), data)
		writeKeys(as(3), keys("after-scale-out", 10))
	})
})
