// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

var _ = Describe("ValkeyStandalone controller", func() {
	var (
		reconciler *ValkeyStandaloneReconciler
		namespace  string
		name       string
		request    reconcile.Request
	)

	BeforeEach(func() {
		reconciler = &ValkeyStandaloneReconciler{Client: k8sClient, Scheme: scheme.Scheme}

		// One namespace per spec, so the objects of one case cannot be mistaken for another's.
		namespace = "standalone-" + randomSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		name = "cache"
		request = reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}
	})

	// create makes the resource under test.
	create := func(mutate func(*valkeyv1alpha1.ValkeyStandalone)) *valkeyv1alpha1.ValkeyStandalone {
		instance := &valkeyv1alpha1.ValkeyStandalone{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
				ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{Version: "9.1"},
			},
		}
		if mutate != nil {
			mutate(instance)
		}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		return instance
	}

	get := func(obj client.Object, objName string) error {
		return k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: objName}, obj)
	}

	Context("when the resource does not exist", func() {
		It("is a no-op rather than an error", func() {
			// A deleted resource must not keep the controller erroring forever; owner
			// references do the cleanup.
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKey{Namespace: namespace, Name: "gone"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
		})
	})

	Context("when the status write conflicts", func() {
		It("schedules another pass instead of dropping this one", func() {
			// The write of one pass comes back as an event while the next pass still reads the
			// version from before. Losing the pass would lose what it concluded about the
			// members, and nothing in Kubernetes wakes the operator when only Valkey changed.
			create(nil)

			reconciler.Client = conflictingStatusClient{Client: k8sClient}

			result, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(requeueConflict))
		})
	})

	Context("when reconciling a minimal resource", func() {
		It("creates the owned objects and reports its status", func() {
			create(nil)

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			By("rendering the configuration into a Secret")
			var config corev1.Secret
			Expect(get(&config, valkey.ConfigSecretName(name))).To(Succeed())
			Expect(config.Data).To(HaveKey(valkey.ConfigFile))

			By("generating a password, because the spec referenced no Secret")
			var auth corev1.Secret
			Expect(get(&auth, valkey.AuthSecretName(name))).To(Succeed())
			Expect(auth.Data["password"]).NotTo(BeEmpty())

			By("creating the headless and client Services")
			var headless, clientSvc corev1.Service
			Expect(get(&headless, valkey.HeadlessServiceName(name))).To(Succeed())
			Expect(headless.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
			Expect(headless.Spec.PublishNotReadyAddresses).To(BeTrue())
			Expect(get(&clientSvc, valkey.ClientServiceName(name))).To(Succeed())
			Expect(clientSvc.Spec.Selector).To(HaveKeyWithValue(valkey.LabelRole, string(valkey.RolePrimary)))

			By("creating the StatefulSet with one member")
			var set appsv1.StatefulSet
			Expect(get(&set, valkey.MembersName(name))).To(Succeed())
			Expect(set.Spec.Replicas).To(Equal(ptr.To(int32(1))))
			Expect(set.Spec.UpdateStrategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))

			By("owning everything it created")
			Expect(set.OwnerReferences).To(HaveLen(1))
			Expect(set.OwnerReferences[0].Kind).To(Equal("ValkeyStandalone"))
			Expect(set.OwnerReferences[0].Controller).To(Equal(ptr.To(true)))

			By("recording the generation the status was computed from")
			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.ObservedGeneration).To(Equal(observed.Generation))
			Expect(observed.Status.AuthSecretName).To(Equal(valkey.AuthSecretName(name)))
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, valkeyv1alpha1.ConditionConfigured)).To(BeTrue())

			By("reporting that the data does not survive a reschedule")
			Expect(observed.Status.Persistent).To(BeFalse())

			By("not being Ready while no member is up")
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeFalse())
		})

		It("writes nothing on a second pass with unchanged input", func() {
			// The whole point of a level based reconciler: an unchanged spec must converge to
			// the same objects without touching them, or the operator fights itself forever.
			create(nil)

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var first appsv1.StatefulSet
			Expect(get(&first, valkey.MembersName(name))).To(Succeed())
			var firstConfig corev1.Secret
			Expect(get(&firstConfig, valkey.ConfigSecretName(name))).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var second appsv1.StatefulSet
			Expect(get(&second, valkey.MembersName(name))).To(Succeed())
			var secondConfig corev1.Secret
			Expect(get(&secondConfig, valkey.ConfigSecretName(name))).To(Succeed())

			Expect(second.ResourceVersion).To(Equal(first.ResourceVersion),
				"the StatefulSet was rewritten by an idempotent pass")
			Expect(secondConfig.ResourceVersion).To(Equal(firstConfig.ResourceVersion),
				"the configuration was rewritten by an idempotent pass")
		})

		It("applies the NetworkPolicy without rewriting it and removes it when switched off", func() {
			instance := create(func(in *valkeyv1alpha1.ValkeyStandalone) {
				in.Spec.NetworkPolicy.Enabled = true
				in.Spec.NetworkPolicy.Operator = &networkingv1.NetworkPolicyPeer{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": "valkey-system",
					}},
					PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
						"app.kubernetes.io/name": "valkey-operator",
					}},
				}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			var first networkingv1.NetworkPolicy
			Expect(get(&first, valkey.NetworkPolicyName(name))).To(Succeed())
			Expect(first.Spec.Ingress).NotTo(BeEmpty())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			var second networkingv1.NetworkPolicy
			Expect(get(&second, valkey.NetworkPolicyName(name))).To(Succeed())
			Expect(second.ResourceVersion).To(Equal(first.ResourceVersion),
				"the NetworkPolicy was rewritten by an idempotent pass")

			Expect(get(instance, name)).To(Succeed())
			instance.Spec.NetworkPolicy.Enabled = false
			Expect(k8sClient.Update(ctx, instance)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(get(&second, valkey.NetworkPolicyName(name)))).To(BeTrue())
		})

		It("keeps the generated password across passes", func() {
			// Regenerating it would lock out every client that already read it.
			create(nil)

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			var first corev1.Secret
			Expect(get(&first, valkey.AuthSecretName(name))).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			var second corev1.Secret
			Expect(get(&second, valkey.AuthSecretName(name))).To(Succeed())

			Expect(second.Data["password"]).To(Equal(first.Data["password"]))
		})
	})

	Context("when a memory limit is set", func() {
		withLimit := func(policy string) string {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Resources = corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				}
				instance.Spec.MaxMemoryPolicy = policy
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var config corev1.Secret
			Expect(get(&config, valkey.ConfigSecretName(name))).To(Succeed())
			return string(config.Data[valkey.ConfigFile])
		}

		It("defaults the eviction policy to noeviction", func() {
			// The default has to survive the API server, not just the renderer: a policy that
			// silently became empty would evict from a store that must not lose data.
			Expect(withLimit("")).To(ContainSubstring("maxmemory-policy noeviction"))
		})

		It("renders the policy the spec asks for", func() {
			Expect(withLimit("allkeys-lru")).To(ContainSubstring("maxmemory-policy allkeys-lru"))
		})
	})

	Context("when the spec references its own auth Secret", func() {
		It("uses it and reports it", func() {
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "own-creds", Namespace: namespace},
				Data:       map[string][]byte{"password": []byte("hunter2")},
			})).To(Succeed())

			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Auth = valkeyv1alpha1.AuthSpec{
					Enabled:   true,
					SecretRef: &corev1.LocalObjectReference{Name: "own-creds"},
				}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.AuthSecretName).To(Equal("own-creds"))

			By("not creating a Secret of its own")
			var generated corev1.Secret
			err = get(&generated, valkey.AuthSecretName(name))
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

			By("rendering the referenced password into the configuration")
			var config corev1.Secret
			Expect(get(&config, valkey.ConfigSecretName(name))).To(Succeed())
			Expect(string(config.Data[valkey.ConfigFile])).To(ContainSubstring("requirepass hunter2"))
		})

		It("fails loudly when the Secret is missing", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Auth = valkeyv1alpha1.AuthSpec{
					Enabled:   true,
					SecretRef: &corev1.LocalObjectReference{Name: "absent"},
				}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeFalse())
		})
	})

	Context("when replicas are requested", func() {
		It("sizes the StatefulSet for the primary plus the replicas and adds the read Service", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var set appsv1.StatefulSet
			Expect(get(&set, valkey.MembersName(name))).To(Succeed())
			Expect(set.Spec.Replicas).To(Equal(ptr.To(int32(3))), "one primary plus two replicas")

			var read corev1.Service
			Expect(get(&read, valkey.ReadServiceName(name))).To(Succeed())
			Expect(read.Spec.Selector).To(HaveKeyWithValue(valkey.LabelRole, string(valkey.RoleReplica)))
		})

		It("creates a disruption budget only once there is something to protect", func() {
			By("a lone member gets none, because a budget would block every drain")
			create(nil)
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var budget policyv1.PodDisruptionBudget
			Expect(apierrors.IsNotFound(get(&budget, valkey.DisruptionBudgetName(name)))).To(BeTrue())

			By("adding a replica brings one")
			var instance valkeyv1alpha1.ValkeyStandalone
			Expect(get(&instance, name)).To(Succeed())
			instance.Spec.Replicas = 1
			Expect(k8sClient.Update(ctx, &instance)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(&budget, valkey.DisruptionBudgetName(name))).To(Succeed())
			Expect(budget.Spec.MaxUnavailable.IntValue()).To(Equal(1))
		})

		It("removes the read Service when the replicas go away", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var read corev1.Service
			Expect(get(&read, valkey.ReadServiceName(name))).To(Succeed())

			var instance valkeyv1alpha1.ValkeyStandalone
			Expect(get(&instance, name)).To(Succeed())
			instance.Spec.Replicas = 0
			Expect(k8sClient.Update(ctx, &instance)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(get(&read, valkey.ReadServiceName(name)))).To(BeTrue())
		})
	})

	Context("when persistence is enabled", func() {
		It("gives the members a claim template and says so in the status", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				size := resourceQuantity("5Gi")
				instance.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{
					Enabled: true,
					Size:    &size,
				}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var set appsv1.StatefulSet
			Expect(get(&set, valkey.MembersName(name))).To(Succeed())
			Expect(set.Spec.VolumeClaimTemplates).To(HaveLen(1))

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Persistent).To(BeTrue())
		})
	})

	Context("when a configuration override is reserved", func() {
		It("refuses the spec instead of rendering something the operator does not own", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Config = map[string]string{"port": "7000"}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			ready := meta.FindStatusCondition(observed.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(ReasonInvalidSpec))
		})
	})

	Context("when TLS asks for cert-manager that is not installed", func() {
		It("reports the missing CRD rather than failing the reconcile forever", func() {
			// No amount of reconciling installs cert-manager, so this is a status, not a retry.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.TLS = valkeyv1alpha1.TLSSpec{
					Enabled:   true,
					IssuerRef: &valkeyv1alpha1.IssuerReference{Name: "ca-issuer"},
				}
			})

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			tls := meta.FindStatusCondition(observed.Status.Conditions, valkeyv1alpha1.ConditionTLSReady)
			Expect(tls).NotTo(BeNil())
			Expect(tls.Status).To(Equal(metav1.ConditionFalse))
			Expect(tls.Reason).To(Equal(ReasonCRDMissing))
		})
	})

	// markReady fakes what a kubelet would do: envtest runs no pods, so the StatefulSet status
	// and the pod objects are written by hand to reach the code that talks to members.
	markReady := func(replicas int32) {
		var set appsv1.StatefulSet
		Expect(get(&set, valkey.MembersName(name))).To(Succeed())
		set.Status.Replicas = replicas
		set.Status.ReadyReplicas = replicas
		set.Status.ObservedGeneration = set.Generation
		Expect(k8sClient.Status().Update(ctx, &set)).To(Succeed())

		for ordinal := int32(0); ordinal < replicas; ordinal++ {
			Expect(k8sClient.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      valkey.PodName(valkey.MembersName(name), ordinal),
					Namespace: namespace,
					Labels:    valkey.SelectorLabels(name, valkey.TopologyStandalone, valkey.ComponentValkey),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "valkey",
					Image: "valkey:9.1",
				}}},
			})).To(Succeed())
		}
	}

	podLabel := func(ordinal int32, key string) string {
		var pod corev1.Pod
		Expect(get(&pod, valkey.PodName(valkey.MembersName(name), ordinal))).To(Succeed())
		return pod.Labels[key]
	}

	fqdn := func(ordinal int32) string {
		return valkey.PodFQDN(
			valkey.PodName(valkey.MembersName(name), ordinal),
			valkey.HeadlessServiceName(name),
			namespace,
		)
	}

	Context("when the members are up", func() {
		It("records the primary and labels the pods so the Services follow", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(3)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", replica(fqdn(0), 100, true, "9.1.0"))
			cluster.set("cache-2", replica(fqdn(0), 100, true, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			result, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			// A member that restarts comes back as its own primary without any watched object
			// changing, so a Ready pass still has to schedule the next look.
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(Equal("cache-0"))
			Expect(observed.Status.ReadyReplicas).To(Equal(int32(2)))
			Expect(observed.Status.Members).To(HaveLen(3))
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeTrue())

			By("putting the role on each pod")
			Expect(podLabel(0, valkey.LabelRole)).To(Equal(string(valkey.RolePrimary)))
			Expect(podLabel(1, valkey.LabelRole)).To(Equal(string(valkey.RoleReplica)))
			Expect(podLabel(2, valkey.LabelRole)).To(Equal(string(valkey.RoleReplica)))

			By("leaving a replica that already follows the right primary alone")
			Expect(cluster.Followed).To(BeEmpty(),
				"re-issuing REPLICAOF would restart the sync and discard a warm replica")
			Expect(cluster.Promoted).To(BeEmpty())
		})

		It("promotes the member that is furthest ahead when nothing is primary", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(3)

			cluster := newFakeCluster()
			cluster.set("cache-0", replica("gone", 10, false, "9.1.0"))
			cluster.set("cache-1", replica("gone", 500, false, "9.1.0"))
			cluster.set("cache-2", replica("gone", 300, false, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(cluster.Promoted).To(Equal([]string{"cache-1"}),
				"the furthest ahead loses the least of what the old primary acknowledged")

			By("not claiming the new role until the member confirms it")
			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(BeEmpty())
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeFalse())
		})

		It("points a replica at the right primary when it followed the wrong one", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 1
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(2)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", replica("some-old-primary", 100, true, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(cluster.Followed).To(Equal([]string{"cache-1->cache-0"}))
		})

		It("forms the topology when every member came up as its own primary", func() {
			// Nothing in a valkey configuration file makes a process a replica, so a new set
			// starts as a row of primaries. Pointing them at one loses nothing while they are
			// empty, and refusing to would leave the instance unusable forever.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 1
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(2)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(0, "9.1.0"))
			cluster.set("cache-1", primary(0, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			By("making the lowest ordinal the primary and following it from the rest")
			Expect(cluster.Followed).To(Equal([]string{"cache-1->cache-0"}))
			Expect(cluster.Promoted).To(BeEmpty(), "an empty member needs no promotion")

			By("not claiming a primary the members have not confirmed yet")
			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(BeEmpty())
		})

		It("attaches a member that came up after the topology was formed", func() {
			// A pod that starts late, or restarts onto an empty data directory, comes back as
			// its own primary. It holds nothing, so attaching it loses nothing, and leaving it
			// alone would mean a replica that never replicates.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(3)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", replica(fqdn(0), 100, true, "9.1.0"))
			cluster.set("cache-2", primary(0, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(cluster.Followed).To(Equal([]string{"cache-2->cache-0"}))
			Expect(cluster.Promoted).To(BeEmpty())
		})

		It("stops when two members that hold data claim the primary role", func() {
			// Picking one and writing to it would diverge the data further, so this is a
			// reported failure and not a repair the operator may attempt.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 1
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(2)

			cluster := newFakeCluster()
			cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
			cluster.set("cache-1", withData(primary(90, "9.1.0"), 7))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred())

			Expect(cluster.Promoted).To(BeEmpty())
			Expect(cluster.Followed).To(BeEmpty())

			By("leaving the pods without a role, so the Service sends traffic to neither")
			Expect(podLabel(0, valkey.LabelRole)).To(BeEmpty())
			Expect(podLabel(1, valkey.LabelRole)).To(BeEmpty())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(BeEmpty())
			ready := meta.FindStatusCondition(observed.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(ReasonSplitPrimary))
		})

		It("does not pick a side because the status names one of the primaries", func() {
			// The sequence a persistent instance goes through: the primary goes away, this
			// reconciler promotes the replica, and then the old primary comes back holding data
			// and calling itself a primary. The status still names the promoted member, but the
			// status is display only. Re-attaching the other member on the strength of it would
			// discard writes on the word of a field the members never confirmed, so the split is
			// reported and left for a person.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 1
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(2)

			cluster := newFakeCluster()
			cluster.set("cache-0", withData(primary(100, "9.1.0"), 12))
			cluster.set("cache-1", replica(fqdn(0), 100, true, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(Equal("cache-0"))

			By("losing cache-0 and promoting cache-1")
			gone := newFakeCluster()
			gone.set("cache-1", withData(primary(100, "9.1.0"), 12))
			reconciler.Dialer = gone.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(Equal("cache-1"))

			Expect(podLabel(1, valkey.LabelRole)).To(Equal(string(valkey.RolePrimary)))
			Expect(podLabel(0, valkey.LabelRole)).NotTo(Equal(string(valkey.RolePrimary)),
				"the member that did not answer no longer carries the label")

			By("and getting cache-0 back as its own primary")
			back := newFakeCluster()
			back.set("cache-0", withData(primary(100, "9.1.0"), 12))
			back.set("cache-1", withData(primary(100, "9.1.0"), 15))
			reconciler.Dialer = back.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred(), "the split is reported and retried with a backoff")

			Expect(back.Followed).To(BeEmpty(), "no member is re-attached")
			Expect(back.Promoted).To(BeEmpty())

			By("leaving no pod labelled primary, because the client Service would send writes to both")
			Expect(podLabel(0, valkey.LabelRole)).NotTo(Equal(string(valkey.RolePrimary)))
			Expect(podLabel(1, valkey.LabelRole)).NotTo(Equal(string(valkey.RolePrimary)))

			Expect(get(&observed, name)).To(Succeed())
			ready := meta.FindStatusCondition(observed.Status.Conditions, "Ready")
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(ReasonSplitPrimary))
			Expect(observed.Status.Primary).To(BeEmpty(), "no member is confirmed as the primary")
		})

		It("is not Ready while a replica has not caught up, and looks again by itself", func() {
			// A replica whose link is still coming up serves stale data and is no failover
			// target. Nothing in Kubernetes changes when it catches up, so a pass that waits
			// for it has to schedule the next one or the instance never reports Ready.
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(3)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", replica(fqdn(0), 100, true, "9.1.0"))
			cluster.set("cache-2", replica(fqdn(0), 20, false, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			result, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.ReadyReplicas).To(Equal(int32(1)))
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeFalse())

			By("and looking again less often once everything is in sync")
			// Not never: a member that restarts comes back as its own primary, and no watched
			// object changes when it does. The interval gets longer, the looking does not stop.
			cluster.set("cache-2", replica(fqdn(0), 100, true, "9.1.0"))
			settled, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(settled.RequeueAfter).To(BeNumerically(">", result.RequeueAfter))
			Expect(get(&observed, name)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeTrue())
		})

		It("is not Ready while a member is unreachable", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				instance.Spec.Replicas = 2
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(3)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			cluster.set("cache-1", replica(fqdn(0), 100, true, "9.1.0"))
			cluster.set("cache-2", &fakeMember{DialError: errUnreachableForTest})
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var observed valkeyv1alpha1.ValkeyStandalone
			Expect(get(&observed, name)).To(Succeed())
			Expect(observed.Status.Primary).To(Equal("cache-0"))
			Expect(observed.Status.Members).To(HaveLen(2), "the unreachable member is not reported as a member")
			Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, "Ready")).To(BeFalse())
		})

		It("does not rewrite a pod label that already matches", func() {
			create(nil)
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markReady(1)

			cluster := newFakeCluster()
			cluster.set("cache-0", primary(100, "9.1.0"))
			reconciler.Dialer = cluster.dialer()

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var first corev1.Pod
			Expect(get(&first, valkey.PodName(valkey.MembersName(name), 0))).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var second corev1.Pod
			Expect(get(&second, valkey.PodName(valkey.MembersName(name), 0))).To(Succeed())
			Expect(second.ResourceVersion).To(Equal(first.ResourceVersion),
				"patching an unchanged label wakes every watcher for nothing")
		})
	})

	Context("when backups are configured", func() {
		enableBackup := func(instance *valkeyv1alpha1.ValkeyStandalone) {
			instance.Spec.Replicas = 1
			instance.Spec.Backup = valkeyv1alpha1.BackupSpec{
				Enabled:  true,
				Schedule: "0 2 * * *",
				Retain:   7,
				S3: &valkeyv1alpha1.S3Spec{
					Bucket:               "backups",
					Prefix:               "valkey/" + name,
					CredentialsSecretRef: corev1.LocalObjectReference{Name: "s3-creds"},
				},
			}
		}

		It("installs the schedule and dumps from a replica", func() {
			create(enableBackup)
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var job batchv1.CronJob
			Expect(get(&job, valkey.BackupScheduleName(name))).To(Succeed())
			Expect(job.Spec.Schedule).To(Equal("0 2 * * *"))

			By("mounting the scripts from a ConfigMap the operator owns")
			var scripts corev1.ConfigMap
			Expect(get(&scripts, valkey.ScriptsConfigMapName(name))).To(Succeed())
			Expect(scripts.Data).To(HaveKey("backup-upload.sh"))

			By("pointing the dump at the read Service, not at the primary")
			// A snapshot makes the source serve a full sync. Taking that off the primary on top
			// of its write load is the thing to avoid.
			init := job.Spec.JobTemplate.Spec.Template.Spec.InitContainers
			Expect(init).To(HaveLen(1))
			Expect(dumpHost(init[0].Args)).To(HavePrefix(valkey.ReadServiceName(name) + "."))
		})

		It("takes a snapshot when one is asked for, and only once", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				enableBackup(instance)
				instance.Annotations = map[string]string{valkey.AnnotationSnapshot: "1792483200"}
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var job batchv1.Job
			Expect(get(&job, valkey.SnapshotJobName(name, "1792483200"))).To(Succeed())
			Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(1))
			Expect(job.OwnerReferences).To(HaveLen(1))

			By("leaving it alone on the next pass")
			// A Job's pod template is immutable, and re-applying one that has already run would
			// take the snapshot a second time.
			before := job.ResourceVersion
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(get(&job, valkey.SnapshotJobName(name, "1792483200"))).To(Succeed())
			Expect(job.ResourceVersion).To(Equal(before))

			var jobs batchv1.JobList
			Expect(k8sClient.List(ctx, &jobs, client.InNamespace(namespace))).To(Succeed())
			Expect(jobs.Items).To(HaveLen(1))
		})

		It("refuses a snapshot request that cannot be part of an object name", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				enableBackup(instance)
				instance.Annotations = map[string]string{
					valkey.AnnotationSnapshot: "2026-10-20T10:00:00Z",
				}
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).To(HaveOccurred())

			var jobs batchv1.JobList
			Expect(k8sClient.List(ctx, &jobs, client.InNamespace(namespace))).To(Succeed())
			Expect(jobs.Items).To(BeEmpty())
		})

		It("dumps from the primary when there is no replica to spare", func() {
			create(func(instance *valkeyv1alpha1.ValkeyStandalone) {
				enableBackup(instance)
				instance.Spec.Replicas = 0
			})
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var job batchv1.CronJob
			Expect(get(&job, valkey.BackupScheduleName(name))).To(Succeed())

			host := dumpHost(job.Spec.JobTemplate.Spec.Template.Spec.InitContainers[0].Args)
			Expect(host).To(HavePrefix(valkey.ClientServiceName(name) + "."))
		})

		It("removes the schedule when backups are turned off", func() {
			create(enableBackup)
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			var job batchv1.CronJob
			Expect(get(&job, valkey.BackupScheduleName(name))).To(Succeed())

			var instance valkeyv1alpha1.ValkeyStandalone
			Expect(get(&instance, name)).To(Succeed())
			instance.Spec.Backup.Enabled = false
			Expect(k8sClient.Update(ctx, &instance)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(get(&job, valkey.BackupScheduleName(name)))).To(BeTrue())
		})

		It("cannot even be created without a destination", func() {
			// The CEL rule makes this state unreachable through the API, which is a stronger
			// guarantee than the reconciler refusing it later: nothing ever exists that the
			// operator would have to handle.
			instance := &valkeyv1alpha1.ValkeyStandalone{
				ObjectMeta: metav1.ObjectMeta{Name: "no-destination", Namespace: namespace},
				Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
					ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
						Version: "9.1",
						Backup:  valkeyv1alpha1.BackupSpec{Enabled: true},
					},
				},
			}

			err := k8sClient.Create(ctx, instance)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("s3 is required when backups are enabled"))
		})

		DescribeTable("validates the destination of a backup",
			func(prefix, endpoint, wantErr string) {
				instance := &valkeyv1alpha1.ValkeyStandalone{
					ObjectMeta: metav1.ObjectMeta{Name: "destination", Namespace: namespace},
					Spec: valkeyv1alpha1.ValkeyStandaloneSpec{
						ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
							Version: "9.1",
							Backup: valkeyv1alpha1.BackupSpec{
								Enabled: true,
								S3: &valkeyv1alpha1.S3Spec{
									Bucket:               "backups",
									Prefix:               prefix,
									Endpoint:             endpoint,
									CredentialsSecretRef: corev1.LocalObjectReference{Name: "s3-creds"},
								},
							},
						},
					},
				}

				err := k8sClient.Create(ctx, instance)
				if wantErr == "" {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(wantErr))
			},
			Entry("rejects an empty prefix", "", "", "s3.prefix is required when backups are enabled"),
			Entry("rejects an http endpoint", "valkey/cache", "http://minio:9000",
				"s3.endpoint must use https://"),
			Entry("accepts an https endpoint", "valkey/cache", "https://minio:9000", ""),
			Entry("accepts AWS S3 without an endpoint", "valkey/cache", "", ""),
		)
	})

	Context("when the resource is being deleted", func() {
		It("does nothing, because owner references clean up", func() {
			instance := create(nil)
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Delete(ctx, instance)).To(Succeed())

			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

// conflictingStatusClient answers every status write with a conflict and passes everything else
// to the client it wraps.
type conflictingStatusClient struct {
	client.Client
}

func (c conflictingStatusClient) Status() client.SubResourceWriter {
	return conflictingStatusWriter{SubResourceWriter: c.Client.Status()}
}

type conflictingStatusWriter struct {
	client.SubResourceWriter
}

func (conflictingStatusWriter) Update(
	_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption,
) error {
	return apierrors.NewConflict(
		schema.GroupResource{Group: valkeyv1alpha1.GroupVersion.Group, Resource: "valkeystandalones"},
		obj.GetName(), errors.New("the object has been modified"))
}
