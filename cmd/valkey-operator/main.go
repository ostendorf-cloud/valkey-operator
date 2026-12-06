// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	// Every Kubernetes client auth plugin, so the manager can talk to a cluster that uses one.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/go-logr/logr"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/controller"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// The markers below cover the manager process itself. The reconcilers carry their own.
//
// Leader election holds a Lease and records events in the operator namespace. That grant lives in
// the namespaced Role in config/rbac/leader_election_role.yaml, not in a marker, because a marker
// without a namespace would widen the cluster wide manager role to every Lease.
// Secure metrics authenticate each scrape with a token review.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// Secure metrics authorize each scrape with a subject access review.
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// version is set at build time.
var version = "dev"

func main() {
	if err := run(); err != nil {
		// The logger may not exist yet when configuration fails, so this one line goes to
		// stderr directly.
		fmt.Fprintf(os.Stderr, "valkey-operator: %v\n", err)
		os.Exit(1)
	}
}

// config is everything the operator is told at startup. Parsed and validated once, here.
type config struct {
	metricsAddress  string
	secureMetrics   bool
	probeAddress    string
	leaderElection  bool
	watchNamespaces []string
	logLevel        slog.Level
	logFormat       string
}

func parseConfig(args []string) (config, error) {
	var (
		cfg        config
		namespaces string
		level      string
	)

	fs := flag.NewFlagSet("valkey-operator", flag.ContinueOnError)
	fs.StringVar(&cfg.metricsAddress, "metrics-bind-address", "0",
		"Address the metrics endpoint binds to, :8443 for HTTPS, :8080 for HTTP, 0 to disable.")
	fs.BoolVar(&cfg.secureMetrics, "metrics-secure", true,
		"Serve metrics over HTTPS with authentication and authorization.")
	fs.StringVar(&cfg.probeAddress, "health-probe-bind-address", ":8081",
		"Address the health and readiness endpoints bind to.")
	fs.BoolVar(&cfg.leaderElection, "leader-elect", false,
		"Elect a leader, so only one replica reconciles.")
	fs.StringVar(&namespaces, "watch-namespaces", "",
		"Comma separated namespaces to watch. Empty watches all of them, which is the default.")
	fs.StringVar(&level, "log-level", "info", "Log level: debug, info, warn or error.")
	fs.StringVar(&cfg.logFormat, "log-format", "json", "Log format: json or text.")

	if err := fs.Parse(args); err != nil {
		return config{}, fmt.Errorf("parse flags: %w", err)
	}

	// Every invalid field is reported together, so a bad deployment is fixed in one pass rather
	// than one restart per mistake.
	var problems []error

	switch strings.ToLower(level) {
	case "debug":
		cfg.logLevel = slog.LevelDebug
	case "info":
		cfg.logLevel = slog.LevelInfo
	case "warn":
		cfg.logLevel = slog.LevelWarn
	case "error":
		cfg.logLevel = slog.LevelError
	default:
		problems = append(problems, fmt.Errorf("log-level %q is not debug, info, warn or error", level))
	}

	if cfg.logFormat != "json" && cfg.logFormat != "text" {
		problems = append(problems, fmt.Errorf("log-format %q is not json or text", cfg.logFormat))
	}

	for _, namespace := range strings.Split(namespaces, ",") {
		namespace = strings.TrimSpace(namespace)
		if namespace != "" {
			cfg.watchNamespaces = append(cfg.watchNamespaces, namespace)
		}
	}

	if len(problems) > 0 {
		return config{}, errors.Join(problems...)
	}
	return cfg, nil
}

func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()

	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		valkeyv1alpha1.AddToScheme,
		// Optional at runtime: the operator creates a Certificate or a ServiceMonitor only when
		// asked to. Registering the types costs nothing when the CRDs are absent, and the
		// reconciler reports a missing CRD in the status rather than failing.
		cmapi.AddToScheme,
		monitoringv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			return nil, fmt.Errorf("build scheme: %w", err)
		}
	}

	return scheme, nil
}

func newLogger(cfg config) logr.Logger {
	opts := &slog.HandlerOptions{Level: cfg.logLevel}

	var handler slog.Handler
	if cfg.logFormat == "text" {
		handler = slog.NewTextHandler(os.Stderr, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	}

	// controller-runtime logs through logr, so slog stays the logging API and logr is the
	// adapter rather than a second logging stack.
	return logr.FromSlogHandler(handler)
}

func run() error {
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		return err
	}

	logger := newLogger(cfg)
	ctrl.SetLogger(logger)
	setupLog := logger.WithName("setup")

	scheme, err := newScheme()
	if err != nil {
		return err
	}

	cacheOptions := cache.Options{}
	if len(cfg.watchNamespaces) > 0 {
		// Scoping the cache is the main memory lever: without it the manager caches every
		// object of every watched kind in the cluster.
		byNamespace := make(map[string]cache.Config, len(cfg.watchNamespaces))
		for _, namespace := range cfg.watchNamespaces {
			byNamespace[namespace] = cache.Config{}
		}
		cacheOptions.DefaultNamespaces = byNamespace
	}

	// Secrets are cached by label, and reads bypass the cache.
	//
	// The Owns watch on Secrets would otherwise make the manager cache every Secret in the
	// cluster. Every Secret the operator creates carries LabelManagedBy, so the cache holds
	// those only and the watch still sees every Secret that has to trigger a reconcile.
	//
	// The operator also reads Secrets it did not create and that carry no such label: the
	// password Secret a spec references and the TLS Secret cert-manager or the user supplies. A
	// cached read would never find them. DisableFor sends every Secret Get to the API server, which
	// also removes the stale read after a Create that readGeneratedAuth has to tolerate.
	cacheOptions.ByObject = map[client.Object]cache.ByObject{
		&corev1.Secret{}: {
			Label: labels.SelectorFromSet(labels.Set{valkey.LabelManagedBy: valkey.ManagedByValue}),
		},
	}
	clientOptions := client.Options{
		Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}},
	}

	metricsOptions := metricsserver.Options{
		BindAddress:   cfg.metricsAddress,
		SecureServing: cfg.secureMetrics,
	}
	if cfg.secureMetrics {
		metricsOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOptions,
		Client:                 clientOptions,
		Metrics:                metricsOptions,
		HealthProbeBindAddress: cfg.probeAddress,
		LeaderElection:         cfg.leaderElection,
		LeaderElectionID:       "valkey-operator.valkey.ostendorf.cloud",
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	// One line per kind, so main stays wiring only and a kind added later is one more line here.
	standalone := &controller.ValkeyStandaloneReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
	if err := standalone.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up valkeystandalone controller: %w", err)
	}

	sentinel := &controller.ValkeySentinelReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
	if err := sentinel.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up valkeysentinel controller: %w", err)
	}

	cluster := &controller.ValkeyClusterReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
	if err := cluster.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up valkeycluster controller: %w", err)
	}

	user := &controller.ValkeyUserReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
	if err := user.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up valkeyuser controller: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}

	setupLog.Info("starting manager",
		"version", version,
		"watchNamespaces", namespaceScope(cfg.watchNamespaces),
	)

	// SetupSignalHandler cancels on SIGINT and SIGTERM, which lets in flight reconciles finish.
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}

	return nil
}

func namespaceScope(namespaces []string) string {
	if len(namespaces) == 0 {
		return "all"
	}
	return strings.Join(namespaces, ",")
}
