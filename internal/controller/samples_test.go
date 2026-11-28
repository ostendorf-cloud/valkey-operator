// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"io/fs"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

var _ = Describe("The sample resources", func() {
	// A sample that the API server rejects is worse than no sample, and the CRDs change often
	// enough that nobody notices by hand.
	It("are accepted by the API server", func() {
		namespace := "samples-" + randomSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())

		// Rooted at the sample directory, so a name out of the listing cannot address anything
		// outside it.
		samples := os.DirFS(filepath.Join("..", "..", "config", "samples"))
		entries, err := fs.ReadDir(samples, ".")
		Expect(err).NotTo(HaveOccurred())

		var applied int
		for _, entry := range entries {
			if entry.IsDir() || entry.Name() == "kustomization.yaml" {
				continue
			}

			raw, err := fs.ReadFile(samples, entry.Name())
			Expect(err).NotTo(HaveOccurred())

			object := &unstructured.Unstructured{}
			Expect(utilyaml.Unmarshal(raw, object)).To(Succeed(), entry.Name())
			object.SetNamespace(namespace)

			Expect(k8sClient.Create(ctx, object)).To(Succeed(), entry.Name())
			applied++
		}

		Expect(applied).To(Equal(4), "one sample per kind")
	})
})
