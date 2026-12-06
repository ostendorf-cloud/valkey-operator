// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package e2e runs the topologies against a real Valkey in a kind cluster. The Taskfile target
// test:e2e builds the operator image, creates the cluster and loads the image. This suite then
// installs cert-manager and the chart, and every spec drives the cluster through the Kubernetes
// API and valkey-cli inside the member pods.
package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

const (
	// certManagerVersion is the chart version of the cert-manager the TLS scenarios install. It
	// matches the cert-manager module in go.mod, which supplies the API types.
	certManagerVersion = "v1.21.3"
	certManagerChart   = "oci://quay.io/jetstack/charts/cert-manager"
	certManagerNS      = "cert-manager"

	operatorNS      = "valkey-operator-system"
	operatorRelease = "valkey-operator"
	chartPath       = "../../charts/valkey-operator"

	// kindContextPrefix guards against running the suite, which installs charts and deletes
	// namespaces, against a cluster that is not a kind cluster.
	kindContextPrefix = "kind-"
)

var (
	ctx       = context.Background()
	restCfg   *rest.Config
	k8s       client.Client
	clientset kubernetes.Interface
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	reporterConfig.Verbose = true
	RunSpecs(t, "E2E Suite", suiteConfig, reporterConfig)
}

var _ = BeforeSuite(func() {
	Expect(valkeyv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(cmapi.AddToScheme(scheme.Scheme)).To(Succeed())

	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	raw, err := loading.Load()
	Expect(err).NotTo(HaveOccurred())
	Expect(raw.CurrentContext).To(HavePrefix(kindContextPrefix),
		"the suite only runs against a kind cluster, the current context is %q", raw.CurrentContext)

	restCfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, nil).ClientConfig()
	Expect(err).NotTo(HaveOccurred())
	k8s, err = client.New(restCfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	clientset, err = kubernetes.NewForConfig(restCfg)
	Expect(err).NotTo(HaveOccurred())

	By("installing cert-manager " + certManagerVersion)
	helm("upgrade", "--install", "cert-manager", certManagerChart,
		"--version", certManagerVersion,
		"--namespace", certManagerNS, "--create-namespace",
		"--set", "crds.enabled=true",
		"--wait", "--timeout", "5m")

	By("installing the operator chart with the locally built image")
	helm("upgrade", "--install", operatorRelease, chartPath,
		"--namespace", operatorNS, "--create-namespace",
		"--set", "image.repository="+envOr("E2E_IMAGE_REPOSITORY", "valkey-operator"),
		"--set", "image.tag="+envOr("E2E_IMAGE_TAG", "e2e"),
		"--set", "image.pullPolicy=Never",
		"--set", "manager.logLevel=debug",
		"--wait", "--timeout", "3m")

	Eventually(func(g Gomega) {
		var dep appsv1.Deployment
		g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: operatorNS, Name: operatorRelease}, &dep)).To(Succeed())
		g.Expect(dep.Status.AvailableReplicas).To(BeNumerically(">=", 1))
	}).WithTimeout(shortWait).WithPolling(pollInterval).Should(Succeed())
})

// A failed spec leaves the pod logs and events of its namespace and of the operator on disk. The
// CI job uploads the directory together with the kind logs.
var _ = ReportAfterEach(func(report SpecReport) {
	if !report.Failed() {
		return
	}
	dir := envOr("E2E_ARTIFACTS_DIR", "artifacts")
	for _, ns := range []string{operatorNS, currentNamespace} {
		if ns == "" {
			continue
		}
		collectNamespace(dir, ns)
	}
	printFailureSummary()
})

// printFailureSummary puts the state that explains a failed spec into the job log, so a first look
// needs no artifact download: the pods of the scenario namespace and the tail of the operator log.
func printFailureSummary() {
	w := GinkgoWriter
	if currentNamespace != "" {
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(currentNamespace)); err == nil {
			fmt.Fprintf(w, "--- pods in %s\n", currentNamespace)
			for i := range pods.Items {
				p := &pods.Items[i]
				restarts := int32(0)
				readyContainers := 0
				for _, cs := range p.Status.ContainerStatuses {
					restarts += cs.RestartCount
					if cs.Ready {
						readyContainers++
					}
				}
				fmt.Fprintf(w, "%s phase=%s ready=%d/%d restarts=%d\n",
					p.Name, p.Status.Phase, readyContainers, len(p.Spec.Containers), restarts)
			}
		}
	}

	tail := int64(60)
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(operatorNS)); err != nil {
		return
	}
	for i := range pods.Items {
		logs, err := clientset.CoreV1().Pods(operatorNS).GetLogs(pods.Items[i].Name, &corev1.PodLogOptions{TailLines: &tail}).DoRaw(ctx)
		if err != nil {
			continue
		}
		fmt.Fprintf(w, "--- last %d lines of %s\n%s\n", tail, pods.Items[i].Name, logs)
	}
}

// currentNamespace is the namespace of the container that is running, set by newNamespace.
var currentNamespace string

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// collectNamespace writes the logs of every container and the events of a namespace below dir.
// It is best effort: a failure to collect is printed and never fails the run.
func collectNamespace(dir, ns string) {
	target := fmt.Sprintf("%s/%s", dir, ns)
	if err := os.MkdirAll(target, 0o750); err != nil {
		GinkgoWriter.Printf("collect %s: %v\n", ns, err)
		return
	}

	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(ns)); err != nil {
		GinkgoWriter.Printf("collect %s: list pods: %v\n", ns, err)
		return
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, c := range pod.Spec.Containers {
			logs, err := clientset.CoreV1().Pods(ns).GetLogs(pod.Name, &corev1.PodLogOptions{Container: c.Name}).DoRaw(ctx)
			if err != nil {
				logs = []byte(err.Error())
			}
			name := fmt.Sprintf("%s/%s.%s.log", target, pod.Name, c.Name)
			if err := os.WriteFile(name, logs, 0o600); err != nil {
				GinkgoWriter.Printf("collect %s: %v\n", name, err)
			}
		}
	}

	events, err := clientset.CoreV1().Events(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		GinkgoWriter.Printf("collect %s: list events: %v\n", ns, err)
		return
	}
	var b strings.Builder
	for _, e := range events.Items {
		fmt.Fprintf(&b, "%s\t%s\t%s/%s\t%s\t%s\n",
			e.LastTimestamp.Format("15:04:05"), e.Type, e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason, e.Message)
	}
	if err := os.WriteFile(target+"/events.txt", []byte(b.String()), 0o600); err != nil {
		GinkgoWriter.Printf("collect %s: %v\n", ns, err)
	}
}
