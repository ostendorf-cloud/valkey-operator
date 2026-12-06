// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var _ = Describe("ValkeyCluster controller", func() {
	var (
		reconciler *ValkeyClusterReconciler
		namespace  string
		name       string
		request    reconcile.Request
	)

	BeforeEach(func() {
		// No member answers: an envtest API server has no Valkey processes behind it, and a
		// fake without members fails every dial at once instead of waiting on DNS.
		reconciler = &ValkeyClusterReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, Dialer: newFakeCluster().dialer(),
		}

		namespace = "cluster-" + randomSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		name = "cache"
		request = reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}
	})

	get := func(obj client.Object, objName string) error {
		return k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: objName}, obj)
	}

	create := func() {
		Expect(k8sClient.Create(ctx, &valkeyv1alpha1.ValkeyCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: valkeyv1alpha1.ValkeyClusterSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
					Version:   "9.1",
					Placement: valkeyv1alpha1.PlacementSpec{PodDisruptionBudget: true},
				},
				Shards:           3,
				ReplicasPerShard: 1,
			},
		})).To(Succeed())
	}

	It("creates one StatefulSet per shard with the update strategy the operator drives", func() {
		create()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		for index := range int32(3) {
			var set appsv1.StatefulSet
			Expect(get(&set, valkey.ShardName(name, index))).To(Succeed())
			Expect(set.Spec.Replicas).To(Equal(ptr.To(int32(2))))
			Expect(set.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
			Expect(set.Spec.Selector.MatchLabels).To(Equal(valkey.ShardSelectorLabels(name, index)))
			Expect(set.OwnerReferences).To(HaveLen(1))
			Expect(set.OwnerReferences[0].Kind).To(Equal("ValkeyCluster"))
		}

		var budget policyv1.PodDisruptionBudget
		Expect(get(&budget, valkey.DisruptionBudgetName(name))).To(Succeed())

		var instance valkeyv1alpha1.ValkeyCluster
		Expect(get(&instance, name)).To(Succeed())
		ready := meta.FindStatusCondition(instance.Status.Conditions, "Ready")
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonWaitingForMembers))
	})

	It("keeps the pods of a shard while no member confirms its primary is on a surviving ordinal", func() {
		create()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		// The StatefulSet controller removes the highest ordinals, and the primary may be one of
		// them, so a lower count waits for the members. No member answers here.
		var instance valkeyv1alpha1.ValkeyCluster
		Expect(get(&instance, name)).To(Succeed())
		instance.Spec.ReplicasPerShard = 0
		Expect(k8sClient.Update(ctx, &instance)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		for index := range int32(3) {
			var set appsv1.StatefulSet
			Expect(get(&set, valkey.ShardName(name, index))).To(Succeed())
			Expect(set.Spec.Replicas).To(Equal(ptr.To(int32(2))))
		}

		// A higher count applies at once.
		Expect(get(&instance, name)).To(Succeed())
		instance.Spec.ReplicasPerShard = 2
		Expect(k8sClient.Update(ctx, &instance)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		for index := range int32(3) {
			var set appsv1.StatefulSet
			Expect(get(&set, valkey.ShardName(name, index))).To(Succeed())
			Expect(set.Spec.Replicas).To(Equal(ptr.To(int32(3))))
		}
	})

	It("writes nothing on a second pass with unchanged input", func() {
		create()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		versions := func() map[string]string {
			result := map[string]string{}
			for index := range int32(3) {
				objName := valkey.ShardName(name, index)
				var set appsv1.StatefulSet
				Expect(get(&set, objName)).To(Succeed())
				result["statefulset/"+objName] = set.ResourceVersion
			}
			var secret corev1.Secret
			Expect(get(&secret, valkey.ConfigSecretName(name))).To(Succeed())
			result["secret/config"] = secret.ResourceVersion
			var budget policyv1.PodDisruptionBudget
			Expect(get(&budget, valkey.DisruptionBudgetName(name))).To(Succeed())
			result["poddisruptionbudget"] = budget.ResourceVersion
			for _, objName := range []string{valkey.ClientServiceName(name), valkey.HeadlessServiceName(name)} {
				var svc corev1.Service
				Expect(get(&svc, objName)).To(Succeed())
				result["service/"+objName] = svc.ResourceVersion
			}
			var instance valkeyv1alpha1.ValkeyCluster
			Expect(get(&instance, name)).To(Succeed())
			result["valkeycluster"] = instance.ResourceVersion
			return result
		}

		first := versions()

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(versions()).To(Equal(first), "an idempotent pass rewrote an owned object")
	})
})
