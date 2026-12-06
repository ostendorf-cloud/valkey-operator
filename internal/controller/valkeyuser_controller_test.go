// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func TestUserRules(t *testing.T) {
	spec := valkeyv1alpha1.ValkeyUserSpec{
		Username: "orders",
		Enabled:  true,
		ACL: valkeyv1alpha1.ACLSpec{
			KeyPatterns:  []string{"orders:*"},
			CommandRules: []string{"+@read"},
		},
	}

	got := userRules(spec, "s3cret")

	// reset has to come first: a later rule is applied to what it leaves, and an earlier one would
	// be wiped by it.
	if len(got) == 0 || got[0] != "reset" {
		t.Fatalf("userRules() = %v, want reset first", got)
	}
	for _, want := range []string{"on", ">s3cret", "~orders:*", "+@read"} {
		if !slices.Contains(got, want) {
			t.Errorf("userRules() = %v, missing %q", got, want)
		}
	}
}

func TestValidateUser(t *testing.T) {
	tests := []struct {
		name     string
		username string
		wantErr  bool
	}{
		{name: "a plain name", username: "orders"},
		{name: "the default user", username: "default", wantErr: true},
		{name: "the default user in another case", username: "Default", wantErr: true},
		{name: "no name", username: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUser(valkeyv1alpha1.ValkeyUserSpec{Username: tt.username})
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateUser() error = %v, wantErr %t", err, tt.wantErr)
			}
			if err != nil && reasonFor(err) != ReasonInvalidSpec {
				t.Errorf("reasonFor() = %q, want %q", reasonFor(err), ReasonInvalidSpec)
			}
		})
	}
}

func TestTargetKindOf(t *testing.T) {
	tests := []struct {
		topology valkey.Topology
		want     valkeyv1alpha1.TargetKind
		wantOK   bool
	}{
		{valkey.TopologyStandalone, valkeyv1alpha1.TargetStandalone, true},
		{valkey.TopologySentinel, valkeyv1alpha1.TargetSentinel, true},
		{valkey.TopologyCluster, valkeyv1alpha1.TargetCluster, true},
		{valkey.Topology("other"), "", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.topology), func(t *testing.T) {
			got, ok := targetKindOf(tt.topology)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("targetKindOf() = %q, %t, want %q, %t", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestReasonForTargetErrors(t *testing.T) {
	if got := reasonFor(errTargetNotFound); got != ReasonTargetNotFound {
		t.Errorf("reasonFor(errTargetNotFound) = %q, want %q", got, ReasonTargetNotFound)
	}
	if got := reasonFor(errors.Join(errTargetPending)); got != ReasonProgressing {
		t.Errorf("reasonFor(errTargetPending) = %q, want %q", got, ReasonProgressing)
	}
}

var _ = Describe("ValkeyUser controller", func() {
	const (
		targetName = "cache"
		userName   = "orders-user"
		username   = "orders"
	)

	var (
		reconciler *ValkeyUserReconciler
		cluster    *fakeCluster
		recorder   *recordingDialer
		namespace  string
		request    reconcile.Request
	)

	BeforeEach(func() {
		cluster = newFakeCluster()
		recorder = &recordingDialer{inner: cluster.dialer()}
		reconciler = &ValkeyUserReconciler{
			Client: k8sClient, Scheme: scheme.Scheme, Dialer: recorder.dial,
		}

		namespace = "user-" + randomSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		request = reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: userName}}
	})

	key := func(name string) client.ObjectKey {
		return client.ObjectKey{Namespace: namespace, Name: name}
	}

	// target creates a standalone instance with its admin password Secret and running member pods.
	// No standalone reconciler runs, so the objects it would create are made here.
	target := func(tls bool, pods ...string) {
		spec := valkeyv1alpha1.ValkeyStandaloneSpec{
			ValkeyCommonSpec: valkeyv1alpha1.ValkeyCommonSpec{
				Version: "9.1",
				Auth:    valkeyv1alpha1.AuthSpec{Enabled: true},
			},
		}
		if tls {
			spec.TLS = valkeyv1alpha1.TLSSpec{
				Enabled:   true,
				SecretRef: &corev1.LocalObjectReference{Name: "cache-certs"},
			}
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-certs", Namespace: namespace},
				Data:       map[string][]byte{tlsCertKey: []byte("x"), tlsKeyKey: []byte("x")},
			})).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, &valkeyv1alpha1.ValkeyStandalone{
			ObjectMeta: metav1.ObjectMeta{Name: targetName, Namespace: namespace},
			Spec:       spec,
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: valkey.AuthSecretName(targetName), Namespace: namespace},
			Data:       map[string][]byte{"password": []byte("admin-pass")},
		})).To(Succeed())

		for _, name := range pods {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					Labels:    valkey.SelectorLabels(targetName, valkey.TopologyStandalone, valkey.ComponentValkey),
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "valkey", Image: "valkey/valkey:9"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.Phase = corev1.PodRunning
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			cluster.set(name, primary(1, "9.1.0"))
		}
	}

	createUser := func(mutate func(*valkeyv1alpha1.ValkeyUser)) *valkeyv1alpha1.ValkeyUser {
		user := &valkeyv1alpha1.ValkeyUser{
			ObjectMeta: metav1.ObjectMeta{Name: userName, Namespace: namespace},
			Spec: valkeyv1alpha1.ValkeyUserSpec{
				TargetRef: valkeyv1alpha1.TargetReference{Kind: valkeyv1alpha1.TargetStandalone, Name: targetName},
				Username:  username,
				ACL:       valkeyv1alpha1.ACLSpec{KeyPatterns: []string{"orders:*"}, CommandRules: []string{"+@read"}},
				Enabled:   true,
			},
		}
		if mutate != nil {
			mutate(user)
		}
		Expect(k8sClient.Create(ctx, user)).To(Succeed())
		return user
	}

	reconcileOnce := func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
	}

	current := func() *valkeyv1alpha1.ValkeyUser {
		var user valkeyv1alpha1.ValkeyUser
		Expect(k8sClient.Get(ctx, request.NamespacedName, &user)).To(Succeed())
		return &user
	}

	ready := func(user *valkeyv1alpha1.ValkeyUser) *metav1.Condition {
		return meta.FindStatusCondition(user.Status.Conditions, "Ready")
	}

	It("creates the account on every member with a generated password", func() {
		target(false, "cache-0", "cache-1")
		createUser(nil)

		reconcileOnce()

		By("keeping a finalizer on the user")
		user := current()
		Expect(user.Finalizers).To(ContainElement(valkeyv1alpha1.Finalizer))

		By("generating the password Secret, owned by the user")
		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, key(valkey.UserSecretName(user)), &secret)).To(Succeed())
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].Kind).To(Equal("ValkeyUser"))
		password := string(secret.Data["password"])
		Expect(password).NotTo(BeEmpty())

		By("applying the rules on both members, starting from reset")
		Expect(cluster.ACLUsers).To(ConsistOf("cache-0:orders", "cache-1:orders"))
		for _, rules := range cluster.ACLRules {
			Expect(strings.HasPrefix(rules, "reset on >"+password)).To(BeTrue(), "rules did not start from reset")
			Expect(rules).To(ContainSubstring("~orders:*"))
			Expect(rules).To(ContainSubstring("+@read"))
		}

		By("reporting it in the status without the password")
		Expect(user.Status.PasswordSecretName).To(Equal(valkey.UserSecretName(user)))
		Expect(user.Status.AppliedToMembers).To(Equal(int32(2)))
		Expect(ready(user)).NotTo(BeNil())
		Expect(ready(user).Status).To(Equal(metav1.ConditionTrue))
		Expect(ready(user).Message).NotTo(ContainSubstring(password))

		By("dialling every member with the admin password of the target")
		Expect(recorder.opts).To(HaveLen(2))
		for _, opts := range recorder.opts {
			Expect(opts.Password).To(Equal("admin-pass"))
			Expect(opts.Port).To(Equal(valkey.PortClient))
		}
	})

	It("keeps the generated password across passes and applies again", func() {
		target(false, "cache-0")
		createUser(nil)

		reconcileOnce()
		var first corev1.Secret
		Expect(k8sClient.Get(ctx, key(userName+"-valkey-user"), &first)).To(Succeed())

		// A member that restarted has lost the account, and the next pass puts it back.
		reconcileOnce()

		var second corev1.Secret
		Expect(k8sClient.Get(ctx, key(userName+"-valkey-user"), &second)).To(Succeed())
		Expect(second.ResourceVersion).To(Equal(first.ResourceVersion), "the generated Secret was rewritten")
		Expect(cluster.ACLUsers).To(Equal([]string{"cache-0:orders", "cache-0:orders"}))
		Expect(cluster.ACLRules[1]).To(Equal(cluster.ACLRules[0]))
	})

	It("adopts a Secret that appeared between the read and the create", func() {
		target(false, "cache-0")
		user := createUser(nil)

		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: valkey.UserSecretName(user), Namespace: namespace},
			Data:       map[string][]byte{"password": []byte("first-writer")},
		})).To(Succeed())

		reconcileOnce()

		Expect(cluster.ACLRules).To(HaveLen(1))
		Expect(cluster.ACLRules[0]).To(ContainSubstring(">first-writer"))
	})

	It("rotates the password when the referenced Secret changes", func() {
		target(false, "cache-0", "cache-1")
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "orders-password", Namespace: namespace},
			Data:       map[string][]byte{"app-key": []byte("old-pass")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		createUser(func(u *valkeyv1alpha1.ValkeyUser) {
			u.Spec.PasswordSecretRef = &corev1.LocalObjectReference{Name: "orders-password"}
			u.Spec.PasswordKey = "app-key"
		})

		reconcileOnce()
		Expect(current().Status.PasswordSecretName).To(Equal("orders-password"))
		Expect(cluster.ACLRules).To(HaveLen(2))
		Expect(cluster.ACLRules[0]).To(ContainSubstring(">old-pass"))

		By("changing the password in the Secret")
		secret.Data["app-key"] = []byte("new-pass")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		reconcileOnce()

		By("replacing it on every member and not adding a second one")
		Expect(cluster.ACLRules).To(HaveLen(4))
		for _, rules := range cluster.ACLRules[2:] {
			Expect(strings.HasPrefix(rules, "reset ")).To(BeTrue())
			Expect(rules).To(ContainSubstring(">new-pass"))
			Expect(rules).NotTo(ContainSubstring("old-pass"))
		}

		By("never creating a Secret of its own")
		var generated corev1.Secret
		err := k8sClient.Get(ctx, key(userName+"-valkey-user"), &generated)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("removes the account from every member on delete", func() {
		target(false, "cache-0", "cache-1")
		user := createUser(nil)
		reconcileOnce()

		Expect(k8sClient.Delete(ctx, user)).To(Succeed())
		reconcileOnce()

		Expect(cluster.ACLDeleted).To(ConsistOf("cache-0:orders", "cache-1:orders"))
		err := k8sClient.Get(ctx, request.NamespacedName, &valkeyv1alpha1.ValkeyUser{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the finalizer was not released")
	})

	It("keeps the finalizer while a running member cannot be reached", func() {
		target(false, "cache-0", "cache-1")
		user := createUser(nil)
		reconcileOnce()

		cluster.members["cache-1"].DialError = errUnreachableForTest
		Expect(k8sClient.Delete(ctx, user)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(current().Finalizers).To(ContainElement(valkeyv1alpha1.Finalizer))

		cluster.members["cache-1"].DialError = nil
		reconcileOnce()
		Expect(apierrors.IsNotFound(
			k8sClient.Get(ctx, request.NamespacedName, &valkeyv1alpha1.ValkeyUser{}))).To(BeTrue())
	})

	It("releases the user when its target is gone", func() {
		createUser(nil)
		reconcileOnce()

		Expect(k8sClient.Delete(ctx, current())).To(Succeed())
		reconcileOnce()

		Expect(cluster.ACLDeleted).To(BeEmpty())
		Expect(apierrors.IsNotFound(
			k8sClient.Get(ctx, request.NamespacedName, &valkeyv1alpha1.ValkeyUser{}))).To(BeTrue())
	})

	It("reports an unknown target in the status", func() {
		createUser(nil)

		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		user := current()
		Expect(ready(user).Status).To(Equal(metav1.ConditionFalse))
		Expect(ready(user).Reason).To(Equal(ReasonTargetNotFound))
		Expect(user.Status.AppliedToMembers).To(BeZero())
		Expect(cluster.ACLUsers).To(BeEmpty())
	})

	It("reports the members it could not reach", func() {
		target(false, "cache-0", "cache-1")
		createUser(nil)
		cluster.members["cache-1"].DialError = errUnreachableForTest

		reconcileOnce()

		user := current()
		Expect(user.Status.AppliedToMembers).To(Equal(int32(1)))
		Expect(ready(user).Status).To(Equal(metav1.ConditionFalse))
		Expect(ready(user).Reason).To(Equal(ReasonUnreachable))
		Expect(ready(user).Message).To(ContainSubstring("cache-1"))
		Expect(cluster.ACLUsers).To(Equal([]string{"cache-0:orders"}))
	})

	It("does not leak the password when a member refuses the user", func() {
		target(false, "cache-0")
		createUser(nil)
		cluster.members["cache-0"].ACLError = errors.New("ACL SETUSER on cache-0: refused by the server with ERR, text withheld")

		reconcileOnce()

		user := current()
		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, key(valkey.UserSecretName(user)), &secret)).To(Succeed())
		Expect(ready(user).Message).NotTo(ContainSubstring(string(secret.Data["password"])))
		Expect(ready(user).Status).To(Equal(metav1.ConditionFalse))
	})

	It("dials with the TLS settings of the target", func() {
		target(true, "cache-0")
		createUser(nil)

		reconcileOnce()

		Expect(recorder.opts).NotTo(BeEmpty())
		for _, opts := range recorder.opts {
			Expect(opts.TLS).NotTo(BeNil())
			Expect(opts.Port).To(Equal(valkey.PortClientTLS))
		}
		Expect(current().Status.AppliedToMembers).To(Equal(int32(1)))

		By("dialling the delete path with them too")
		recorder.opts = nil
		Expect(k8sClient.Delete(ctx, current())).To(Succeed())
		reconcileOnce()

		Expect(cluster.ACLDeleted).To(ConsistOf("cache-0:orders"))
		Expect(recorder.opts).NotTo(BeEmpty())
		for _, opts := range recorder.opts {
			Expect(opts.TLS).NotTo(BeNil())
			Expect(opts.Port).To(Equal(valkey.PortClientTLS))
		}
	})

	It("rejects a change of the target", func() {
		target(false, "cache-0")
		createUser(nil)

		user := current()
		user.Spec.TargetRef.Name = "other"
		err := k8sClient.Update(ctx, user)

		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("targetRef is immutable"))
	})

	It("does not report a pod that has not started as unreachable", func() {
		target(false, "cache-0")
		Expect(k8sClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cache-1",
				Namespace: namespace,
				Labels:    valkey.SelectorLabels(targetName, valkey.TopologyStandalone, valkey.ComponentValkey),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "valkey", Image: "valkey/valkey:9"}}},
		})).To(Succeed())
		createUser(nil)

		reconcileOnce()

		user := current()
		Expect(user.Status.AppliedToMembers).To(Equal(int32(1)))
		Expect(ready(user).Status).To(Equal(metav1.ConditionTrue))
		Expect(cluster.ACLUsers).To(Equal([]string{"cache-0:orders"}))
	})

	It("leaves a username to the oldest user that holds it", func() {
		target(false, "cache-0")
		createUser(nil)
		reconcileOnce()

		// Created later, and its name sorts last, so the first user wins either way.
		Expect(k8sClient.Create(ctx, &valkeyv1alpha1.ValkeyUser{
			ObjectMeta: metav1.ObjectMeta{Name: "zzz-user", Namespace: namespace},
			Spec:       current().Spec,
		})).To(Succeed())
		second := reconcile.Request{NamespacedName: key("zzz-user")}

		_, err := reconciler.Reconcile(ctx, second)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.Reconcile(ctx, second)
		Expect(err).NotTo(HaveOccurred())

		var loser valkeyv1alpha1.ValkeyUser
		Expect(k8sClient.Get(ctx, key("zzz-user"), &loser)).To(Succeed())
		Expect(ready(&loser).Status).To(Equal(metav1.ConditionFalse))
		Expect(ready(&loser).Reason).To(Equal(ReasonUsernameConflict))
		Expect(ready(&loser).Message).To(ContainSubstring(userName))
		Expect(loser.Status.PasswordSecretName).To(BeEmpty())
		Expect(cluster.ACLUsers).To(Equal([]string{"cache-0:orders"}))

		By("not taking the account from the winner when the loser is deleted")
		Expect(k8sClient.Delete(ctx, &loser)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, second)
		Expect(err).NotTo(HaveOccurred())
		Expect(cluster.ACLDeleted).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("zzz-user"), &loser))).To(BeTrue())
	})

	It("waits for the certificate of a TLS target", func() {
		target(false, "cache-0")
		var standalone valkeyv1alpha1.ValkeyStandalone
		Expect(k8sClient.Get(ctx, key(targetName), &standalone)).To(Succeed())
		standalone.Spec.TLS = valkeyv1alpha1.TLSSpec{
			Enabled: true, SecretRef: &corev1.LocalObjectReference{Name: "missing"},
		}
		Expect(k8sClient.Update(ctx, &standalone)).To(Succeed())
		createUser(nil)

		reconcileOnce()

		Expect(recorder.opts).To(BeEmpty(), "dialled a TLS target without its certificate")
		Expect(ready(current()).Reason).To(Equal(ReasonProgressing))
	})

	It("refuses the default user", func() {
		target(false, "cache-0")
		createUser(func(u *valkeyv1alpha1.ValkeyUser) { u.Spec.Username = "default" })

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())

		Expect(ready(current()).Reason).To(Equal(ReasonInvalidSpec))
		Expect(cluster.ACLUsers).To(BeEmpty())

		By("not touching the default user on delete either")
		Expect(k8sClient.Delete(ctx, current())).To(Succeed())
		reconcileOnce()
		Expect(cluster.ACLDeleted).To(BeEmpty())
	})

	It("waits for a target that has no members yet", func() {
		target(false)
		createUser(nil)

		reconcileOnce()

		Expect(ready(current()).Reason).To(Equal(ReasonWaitingForMembers))
	})
})
