// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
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
		{"", "secrets", all},
		{"", "configmaps", all},
		{"apps", "statefulsets", all},
		{"policy", "poddisruptionbudgets", all},
		{"batch", "cronjobs", all},
		{"batch", "jobs", []string{"get", "list", "watch", "create", "delete"}},
		{"cert-manager.io", "certificates", all},
		{"monitoring.coreos.com", "servicemonitors", all},
		{"valkey.ostendorf.cloud", "valkeystandalones", all},
		{"valkey.ostendorf.cloud", "valkeystandalones/status", []string{"get", "update", "patch"}},
		{"valkey.ostendorf.cloud", "valkeystandalones/finalizers", []string{"update"}},
		{"coordination.k8s.io", "leases", all},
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

	// No event recorder exists, so the manager role carries no events grant.
	if granted("", "events", "create") {
		t.Error("role grants events, which no controller records")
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

	// upgrade.go deletes a member pod to roll it. Without the delete verb the first step fails.
	It("lets the rolling upgrade delete a pod", func() {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "member-0", Namespace: namespace},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "valkey", Image: "valkey/valkey:9"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())

		// The authorizer sees the new binding after a short delay.
		Eventually(func() error {
			return restricted.Delete(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "member-0", Namespace: namespace},
			})
		}).Should(Succeed())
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
