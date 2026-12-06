// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var _ = Describe("ValkeySentinel controller", func() {
	var (
		reconciler *ValkeySentinelReconciler
		namespace  string
		name       string
		request    reconcile.Request
	)

	BeforeEach(func() {
		reconciler = &ValkeySentinelReconciler{Client: k8sClient, Scheme: scheme.Scheme}

		namespace = "sentinel-" + randomSuffix()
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
		Expect(k8sClient.Create(ctx, &valkeyv1alpha1.ValkeySentinel{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: valkeyv1alpha1.ValkeySentinelSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
					Version:   "9.1",
					Placement: valkeyv1alpha1.PlacementSpec{PodDisruptionBudget: true},
				},
				Replicas: 3,
				Sentinel: valkeyv1alpha1.SentinelSpec{Replicas: 3, Quorum: 2},
			},
		})).To(Succeed())
	}

	It("creates the members, the sentinels and their Services", func() {
		create()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		By("creating the member StatefulSet with the update strategy the operator drives")
		var members appsv1.StatefulSet
		Expect(get(&members, valkey.MembersName(name))).To(Succeed())
		Expect(members.Spec.Replicas).To(Equal(ptr.To(int32(3))))
		Expect(members.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
		Expect(members.OwnerReferences).To(HaveLen(1))
		Expect(members.OwnerReferences[0].Kind).To(Equal("ValkeySentinel"))

		By("creating the sentinel StatefulSet")
		var sentinels appsv1.StatefulSet
		Expect(get(&sentinels, valkey.SentinelName(name))).To(Succeed())
		Expect(sentinels.Spec.Replicas).To(Equal(ptr.To(int32(3))))

		By("creating the Services")
		var clientSvc, sentinelSvc corev1.Service
		Expect(get(&clientSvc, valkey.ClientServiceName(name))).To(Succeed())
		Expect(clientSvc.Spec.Selector).To(HaveKeyWithValue(valkey.LabelRole, string(valkey.RolePrimary)))
		Expect(get(&sentinelSvc, valkey.SentinelServiceName(name))).To(Succeed())
	})

	It("writes nothing on a second pass with unchanged input", func() {
		create()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		versions := func() map[string]string {
			result := map[string]string{}
			for _, objName := range []string{valkey.MembersName(name), valkey.SentinelName(name)} {
				var set appsv1.StatefulSet
				Expect(get(&set, objName)).To(Succeed())
				result["statefulset/"+objName] = set.ResourceVersion
			}
			for _, objName := range []string{valkey.ConfigSecretName(name), valkey.SentinelName(name) + "-config"} {
				var secret corev1.Secret
				Expect(get(&secret, objName)).To(Succeed())
				result["secret/"+objName] = secret.ResourceVersion
			}
			for _, objName := range []string{valkey.DisruptionBudgetName(name), valkey.SentinelName(name)} {
				var budget policyv1.PodDisruptionBudget
				Expect(get(&budget, objName)).To(Succeed())
				result["poddisruptionbudget/"+objName] = budget.ResourceVersion
			}
			for _, objName := range []string{valkey.ClientServiceName(name), valkey.SentinelServiceName(name)} {
				var svc corev1.Service
				Expect(get(&svc, objName)).To(Succeed())
				result["service/"+objName] = svc.ResourceVersion
			}
			return result
		}

		first := versions()

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(versions()).To(Equal(first), "an idempotent pass rewrote an owned object")
	})
})
