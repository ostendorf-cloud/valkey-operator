// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// loadManagerRole reads the role controller-gen generated from the RBAC markers.
func loadManagerRole() (*rbacv1.ClusterRole, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read role: %w", err)
	}
	role := &rbacv1.ClusterRole{}
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(role); err != nil {
		return nil, fmt.Errorf("decode role: %w", err)
	}
	return role, nil
}

// TestManagerRoleGrantsWhatTheControllersUse reads the generated role without a control plane, so
// it also runs where envtest cannot start. Each entry is a call the controllers make.
func TestManagerRoleGrantsWhatTheControllersUse(t *testing.T) {
	role, err := loadManagerRole()
	if err != nil {
		t.Fatal(err)
	}

	granted := func(group, resource, verb string) bool {
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, group) &&
				slices.Contains(rule.Resources, resource) &&
				slices.Contains(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}

	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	tests := []struct {
		group    string
		resource string
		verbs    []string
	}{
		{"", "pods", []string{"get", "list", "watch", "patch", "delete"}},
		{"", "services", all},
		{"", "secrets", []string{"get", "list", "watch", "create", "patch", "delete"}},
		{"", "configmaps", all},
		{"apps", "statefulsets", all},
		{"policy", "poddisruptionbudgets", all},
		{"networking.k8s.io", "networkpolicies", all},
		{"batch", "cronjobs", all},
		{"batch", "jobs", []string{"get", "list", "watch", "create", "delete"}},
		{"cert-manager.io", "certificates", all},
		{"monitoring.coreos.com", "servicemonitors", all},
		{"valkey.ostendorf.cloud", "valkeystandalones", all},
		{"valkey.ostendorf.cloud", "valkeystandalones/status", []string{"get", "update", "patch"}},
		{"valkey.ostendorf.cloud", "valkeystandalones/finalizers", []string{"update"}},
		{"valkey.ostendorf.cloud", "valkeyclusters", all},
		{"valkey.ostendorf.cloud", "valkeyclusters/status", []string{"get", "update", "patch"}},
		{"valkey.ostendorf.cloud", "valkeyclusters/finalizers", []string{"update"}},
		{"valkey.ostendorf.cloud", "valkeyusers", all},
		{"valkey.ostendorf.cloud", "valkeyusers/status", []string{"get", "update", "patch"}},
		{"valkey.ostendorf.cloud", "valkeyusers/finalizers", []string{"update"}},
		{"authentication.k8s.io", "tokenreviews", []string{"create"}},
		{"authorization.k8s.io", "subjectaccessreviews", []string{"create"}},
	}
	for _, tt := range tests {
		for _, verb := range tt.verbs {
			t.Run(tt.group+"/"+tt.resource+"/"+verb, func(t *testing.T) {
				if !granted(tt.group, tt.resource, verb) {
					t.Errorf("role does not grant %s on %s in group %q", verb, tt.resource, tt.group)
				}
			})
		}
	}

	// Secrets are created, applied and deleted. An update would be a write the operator never
	// makes.
	if granted("", "secrets", "update") {
		t.Error("role grants update on secrets, which no controller calls")
	}

	// No event recorder exists, so the manager role carries no events grant.
	if granted("", "events", "create") {
		t.Error("role grants events, which no controller records")
	}

	// Leader election runs in the operator namespace. The namespaced leader election Role holds
	// that grant, so the cluster wide role must not reach every Lease.
	for _, verb := range all {
		if granted("coordination.k8s.io", "leases", verb) {
			t.Errorf("cluster wide role grants %s on leases", verb)
		}
	}
}

// TestLeaderElectionRoleGrantsLeases keeps the namespaced Role in step with what leader election
// needs: the Lease itself and the events it records.
func TestLeaderElectionRoleGrantsLeases(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "leader_election_role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.Role{}
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096).Decode(role); err != nil {
		t.Fatal(err)
	}

	granted := func(group, resource, verb string) bool {
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, group) &&
				slices.Contains(rule.Resources, resource) &&
				slices.Contains(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}
	for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete"} {
		if !granted("coordination.k8s.io", "leases", verb) {
			t.Errorf("leader election role does not grant %s on leases", verb)
		}
	}
	for _, verb := range []string{"create", "patch"} {
		if !granted("", "events", verb) {
			t.Errorf("leader election role does not grant %s on events", verb)
		}
	}
}

var _ = Describe("The generated manager role", func() {
	var (
		namespace  string
		restricted client.Client
	)

	BeforeEach(func() {
		suffix := randomSuffix()
		namespace = "rbac-" + suffix
		user := "rbac-user-" + suffix

		role, err := loadManagerRole()
		Expect(err).NotTo(HaveOccurred())
		// A per spec name keeps the specs apart, because envtest keeps cluster objects.
		role.Name = "manager-role-" + suffix
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "manager-rolebinding-" + suffix},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		impersonating := rest.CopyConfig(cfg)
		impersonating.Impersonate = rest.ImpersonationConfig{UserName: user}
		restricted, err = client.New(impersonating, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
	})

	// advanceUpgrade gets and deletes a member pod to roll it. Without the delete verb the step fails.
	It("lets the rolling upgrade restart a pod", func() {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "member-0", Namespace: namespace},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "valkey", Image: "valkey/valkey:9"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())

		noFailover := func(context.Context, string) error {
			Fail("a pod restart must not ask for a failover")
			return nil
		}

		// The authorizer sees the new binding after a short delay.
		Eventually(func() error {
			return advanceUpgrade(ctx, restricted, namespace, noFailover, upgradeStep{RestartPod: "member-0"})
		}).Should(Succeed())

		// No kubelet runs in envtest, so the pod stays terminating instead of disappearing.
		got := &corev1.Pod{}
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), got)
		if err == nil {
			Expect(got.DeletionTimestamp).NotTo(BeNil())
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	// The role is least privilege: what the controllers do not use stays denied.
	It("denies what the controllers do not use", func() {
		Eventually(func() error {
			return restricted.Get(ctx, client.ObjectKey{Name: "member-0", Namespace: namespace}, &corev1.Pod{})
		}).Should(Satisfy(apierrors.IsNotFound))

		Expect(apierrors.IsForbidden(restricted.Create(ctx, &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: "unused", Namespace: namespace},
		}))).To(BeTrue())
		Expect(apierrors.IsForbidden(restricted.Delete(ctx, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "any"},
		}))).To(BeTrue())
	})
})
