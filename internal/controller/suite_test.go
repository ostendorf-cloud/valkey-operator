// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	Expect(valkeyv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())
	// The cert-manager and Prometheus CRDs are deliberately not installed here. The types are
	// registered so the reconciler can build those objects, and the tests then cover what it
	// does when the CRDs are absent, which is the common case in a cluster.
	Expect(cmapi.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(monitoringv1.AddToScheme(scheme.Scheme)).To(Succeed())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	if dir := envTestBinaryDir(); dir != "" {
		testEnv.BinaryAssetsDirectory = dir
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	Expect(testEnv.Stop()).To(Succeed())
})

// envTestBinaryDir finds the control plane binaries when KUBEBUILDER_ASSETS is not set, which is
// the case when the tests are started from an editor rather than through task.
//
// A missing directory is the normal case and not worth a log line: task sets KUBEBUILDER_ASSETS
// from setup-envtest, and envtest then finds the binaries without this fallback.
func envTestBinaryDir() string {
	base := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(base)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				return filepath.Join(base, entry.Name())
			}
		}
	}
	return fetchEnvTestAssets()
}

// envTestVersion is the control plane these tests run against, matching ENVTEST_K8S_VERSION in the
// Taskfile. Bumped deliberately, to a release setup-envtest provides. It does not have to match
// the client-go and apimachinery versions in go.mod.
const envTestVersion = "1.36.2"

// envTestVersionPattern is what an override has to look like to be used at all.
var envTestVersionPattern = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)

// fetchEnvTestAssets asks setup-envtest where the control plane binaries are, downloading them on
// a first run.
//
// The suite prepares itself because CI invokes a bare `go test ./...` with no preparation step, and
// a control plane that is merely absent would look like a broken test. setup-envtest is pinned in
// mise.toml, so CI and a machine fetch the same version, and it caches.
func fetchEnvTestAssets() string {
	if os.Getenv("KUBEBUILDER_ASSETS") != "" {
		// envtest reads that itself, and a second opinion here would override it.
		return ""
	}

	version := envTestVersion
	if override := os.Getenv("ENVTEST_K8S_VERSION"); envTestVersionPattern.MatchString(override) {
		version = override
	}

	// The version is matched against a pattern above and passed as one argument of an exec, never
	// through a shell, so it cannot carry anything but a version.
	//nolint:gosec // the version is matched against envTestVersionPattern
	out, err := exec.CommandContext(
		context.Background(), "setup-envtest", "use", version, "-p", "path",
	).Output()
	if err != nil {
		// Reported by testEnv.Start() failing, which says what is missing more precisely than
		// anything that could be said here.
		return ""
	}
	return strings.TrimSpace(string(out))
}
