// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// The values below are canaries. They look like real credentials and appear nowhere in the
// operator's own output unless a builder puts them there.
const (
	instanceCanary = "Zk3-canary-instance-password_7QwXe"
	userCanary     = "u-canary-user-password_Lm9Rt2"
)

// secretCanaries is every form a credential takes on its way into Valkey: the clear passwords,
// the sha256 form an ACL file stores (the "#" rule), and the clear ACL rule SETUSER receives.
func secretCanaries() []string {
	userHash := sha256.Sum256([]byte(userCanary))
	instanceHash := sha256.Sum256([]byte(instanceCanary))

	return []string{
		instanceCanary,
		userCanary,
		hex.EncodeToString(instanceHash[:]),
		hex.EncodeToString(userHash[:]),
		">" + userCanary,
	}
}

// leaksIn names every place in a ConfigMap that carries one of the canaries. A ConfigMap is
// readable by anything that can read the namespace, so no field of it may hold a credential.
func leaksIn(cm *corev1.ConfigMap, canaries []string) []string {
	var found []string

	check := func(where, value string) {
		for _, canary := range canaries {
			if strings.Contains(value, canary) {
				found = append(found, where)
				return
			}
		}
	}

	for key, value := range cm.Data {
		check("data["+key+"]", key+"\n"+value)
	}
	for key, value := range cm.BinaryData {
		check("binaryData["+key+"]", key+"\n"+string(value))
	}

	found = append(found, metadataLeaks(cm.ObjectMeta, canaries)...)
	sort.Strings(found)

	return found
}

// metadataLeaks names every place in object metadata that carries one of the canaries. Metadata is
// readable by anyone who can list the object kind, and it ends up in events, logs and dashboards,
// so a credential has no business in a name, a label or an annotation.
func metadataLeaks(meta metav1.ObjectMeta, canaries []string) []string {
	var found []string

	check := func(where, value string) {
		for _, canary := range canaries {
			if strings.Contains(value, canary) {
				found = append(found, where)
				return
			}
		}
	}

	check("name", meta.Name)
	for key, value := range meta.Labels {
		check("labels["+key+"]", key+"="+value)
	}
	for key, value := range meta.Annotations {
		check("annotations["+key+"]", key+"="+value)
	}

	sort.Strings(found)
	return found
}

// Where the builders put metadata. Every workload and Service the package builds is listed, with
// the pod templates and the claim template nested in them.
const (
	metaStatefulSet         = "statefulset"
	metaStatefulSetTemplate = "statefulset pod template"
	metaStatefulSetClaim    = "statefulset data claim"
	metaHeadless            = "headless service"
	metaClient              = "client service"
	metaRead                = "read service"
	metaSentinel            = "sentinel service"
	metaMetrics             = "metrics service"
	metaCronJob             = "cronjob"
	metaCronJobTemplate     = "cronjob job template"
	metaCronJobPod          = "cronjob pod template"
	metaSnapshot            = "snapshot job"
	metaSnapshotPod         = "snapshot job pod template"
)

// builtMetadata renders one of every workload and Service builder and returns the metadata of each
// object, keyed by where it sits. labels and annotations are the free form input a user controls
// and the builders copy through.
func builtMetadata(t *testing.T, labels, annotations map[string]string) map[string]metav1.ObjectMeta {
	t.Helper()

	members := baseOptions()
	members.Labels = maps.Clone(labels)
	members.Spec.PodLabels = maps.Clone(labels)
	members.Spec.PodAnnotations = maps.Clone(annotations)
	members.Spec.Persistence = valkeyv1alpha1.PersistenceSpec{Enabled: true}
	set := MemberStatefulSet(members)

	backup := backupOptions()
	backup.Labels = maps.Clone(labels)
	cron, err := BackupCronJob(backup)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}
	snapshot, err := SnapshotJob(backup, "before-upgrade")
	if err != nil {
		t.Fatalf("SnapshotJob() unexpected error: %v", err)
	}

	service := func(build func(map[string]string) *corev1.Service) metav1.ObjectMeta {
		return build(maps.Clone(labels)).ObjectMeta
	}

	return map[string]metav1.ObjectMeta{
		metaStatefulSet:         set.ObjectMeta,
		metaStatefulSetTemplate: set.Spec.Template.ObjectMeta,
		metaStatefulSetClaim:    set.Spec.VolumeClaimTemplates[0].ObjectMeta,
		metaHeadless: service(func(l map[string]string) *corev1.Service {
			return HeadlessService("cache", "data", TopologySentinel, true, l)
		}),
		metaClient: service(func(l map[string]string) *corev1.Service {
			return ClientService("cache", "data", TopologySentinel, true, l)
		}),
		metaRead: service(func(l map[string]string) *corev1.Service {
			return ReadService("cache", "data", TopologySentinel, true, l)
		}),
		metaSentinel: service(func(l map[string]string) *corev1.Service {
			return SentinelService("cache", "data", true, l)
		}),
		metaMetrics: service(func(l map[string]string) *corev1.Service {
			return MetricsService("cache", "data", TopologySentinel, l)
		}),
		metaCronJob:         cron.ObjectMeta,
		metaCronJobTemplate: cron.Spec.JobTemplate.ObjectMeta,
		metaCronJobPod:      cron.Spec.JobTemplate.Spec.Template.ObjectMeta,
		metaSnapshot:        snapshot.ObjectMeta,
		metaSnapshotPod:     snapshot.Spec.Template.ObjectMeta,
	}
}

func TestScriptsConfigMapCarriesNoSecretValue(t *testing.T) {
	// The only ConfigMap the package builds. The scripts get their credentials from environment
	// variables that reference a Secret. ScriptsConfigMap takes no credential as input, so a
	// canary search over its output could never fail. What can go wrong is a script that embeds
	// a credential of its own, whatever it looks like, and the search below looks for that.
	cm, err := ScriptsConfigMap("cache", "data", map[string]string{"app.kubernetes.io/name": "valkey"})
	if err != nil {
		t.Fatalf("ScriptsConfigMap() unexpected error: %v", err)
	}

	if len(cm.Data) == 0 {
		t.Fatal("the ConfigMap is empty, so the check below proves nothing")
	}

	for name, body := range cm.Data {
		for _, forbidden := range []string{"AWS_SECRET_ACCESS_KEY=", "VALKEYCLI_AUTH=", "requirepass", "auth-pass"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("%s assigns or configures a credential: found %q", name, forbidden)
			}
		}
	}
}

func TestLeakCheckFlagsASecretInAConfigMap(t *testing.T) {
	// Without these cases the test above would pass whatever the detector did. Each ConfigMap
	// here is the mistake the check exists to catch.
	rendered := Render(Settings{Topology: TopologyStandalone, Password: instanceCanary})
	sentinel := RenderSentinel(SentinelSettings{
		GroupName: "cache", PrimaryHost: "cache-0.cache-headless", PrimaryPort: PortClient,
		Quorum: 2, DownAfterMilliseconds: 5000, FailoverTimeoutMilliseconds: 60000,
		Password: instanceCanary,
	})
	aclRule := strings.Join(ACLRules(ACLUser{
		Name: "app", Password: userCanary, Enabled: true, KeyPatterns: []string{"app:*"},
	}), " ")
	userHash := sha256.Sum256([]byte(userCanary))

	tests := []struct {
		name string
		cm   corev1.ConfigMap
		want []string
	}{
		{
			name: "rendered valkey.conf in data",
			cm:   corev1.ConfigMap{Data: map[string]string{ConfigFile: rendered}},
			want: []string{"data[" + ConfigFile + "]"},
		},
		{
			name: "rendered sentinel.conf in data",
			cm:   corev1.ConfigMap{Data: map[string]string{SentinelConfigFile: sentinel}},
			want: []string{"data[" + SentinelConfigFile + "]"},
		},
		{
			name: "acl rules in data",
			cm:   corev1.ConfigMap{Data: map[string]string{"users.acl": "user app " + aclRule}},
			want: []string{"data[users.acl]"},
		},
		{
			name: "acl hash in data",
			cm:   corev1.ConfigMap{Data: map[string]string{"users.acl": "user app on #" + hex.EncodeToString(userHash[:])}},
			want: []string{"data[users.acl]"},
		},
		{
			name: "password in binary data",
			cm:   corev1.ConfigMap{BinaryData: map[string][]byte{"auth": []byte(instanceCanary)}},
			want: []string{"binaryData[auth]"},
		},
		{
			name: "password in an annotation",
			cm: corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"note": instanceCanary}},
			},
			want: []string{"annotations[note]"},
		},
		{
			name: "password in a label",
			cm: corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"auth": instanceCanary}},
			},
			want: []string{"labels[auth]"},
		},
		{
			name: "no secret value",
			cm:   corev1.ConfigMap{Data: map[string]string{"run.sh": "#!/bin/sh\nset -eu\n"}},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := leaksIn(&tt.cm, secretCanaries())
			if !slices.Equal(got, tt.want) {
				t.Errorf("leaksIn() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRenderedConfigsReachOnlySecrets(t *testing.T) {
	// requirepass and sentinel auth-pass have no file based variant, so the rendered files do
	// hold the password. What matters is that the only builders wrapping them return a Secret.
	labels := map[string]string{"app.kubernetes.io/instance": "cache"}

	valkeyConf := Render(Settings{Topology: TopologySentinel, Password: instanceCanary})
	sentinelConf := RenderSentinel(SentinelSettings{
		GroupName: "cache", PrimaryHost: "cache-0.cache-headless", PrimaryPort: PortClient,
		Quorum: 2, DownAfterMilliseconds: 5000, FailoverTimeoutMilliseconds: 60000,
		Password: instanceCanary,
	})

	// The canary is in the render, otherwise the assertions on the wrapper prove nothing.
	if !strings.Contains(valkeyConf, "requirepass "+instanceCanary) {
		t.Fatal("valkey.conf does not carry the password, the test input is wrong")
	}
	if !strings.Contains(sentinelConf, "sentinel auth-pass cache "+instanceCanary) {
		t.Fatal("sentinel.conf does not carry the password, the test input is wrong")
	}

	tests := []struct {
		name   string
		secret *corev1.Secret
		key    string
	}{
		{"valkey.conf", ConfigSecret("cache", "data", valkeyConf, labels), ConfigFile},
		{"sentinel.conf", SentinelConfigSecret("cache", "data", sentinelConf, labels), SentinelConfigFile},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.secret.Type != corev1.SecretTypeOpaque {
				t.Errorf("Type = %q, want %q", tt.secret.Type, corev1.SecretTypeOpaque)
			}
			if !strings.Contains(string(tt.secret.Data[tt.key]), instanceCanary) {
				t.Errorf("Data[%q] lost the password", tt.key)
			}

			// A Secret in StringData would be fine too, but metadata is readable by anyone who
			// can list objects, so it must stay clean.
			for key, value := range tt.secret.Annotations {
				if strings.Contains(value, instanceCanary) {
					t.Errorf("annotation %q carries the password", key)
				}
			}
			for key, value := range tt.secret.Labels {
				if strings.Contains(value, instanceCanary) {
					t.Errorf("label %q carries the password", key)
				}
			}
		})
	}
}

func TestWorkloadMetadataCarriesNoSecretValue(t *testing.T) {
	// None of these builders receives a password. The Valkey password and the S3 keys reach the
	// pods through secretKeyRef, so only the names of the Secrets are inputs. This keeps the
	// metadata of every workload and Service clean, so a builder that later takes a password has
	// to be fed one here before it can put it in a label or an annotation unseen.
	metas := builtMetadata(t,
		map[string]string{"app.kubernetes.io/managed-by": "valkey-operator"},
		map[string]string{"example.com/owner": "platform"},
	)

	for where, meta := range metas {
		t.Run(where, func(t *testing.T) {
			if found := metadataLeaks(meta, secretCanaries()); len(found) != 0 {
				t.Errorf("secret value in the metadata of the %s at %v", where, found)
			}
		})
	}
}

func TestExporterCarriesNoSecretValue(t *testing.T) {
	// The exporter needs the password, so this is the one container where a literal would be an
	// easy mistake. The builder receives no password, only the Secret reference, so the check is
	// that the credential variable is a reference and that no env value, argument or command
	// carries a canary.
	opts := baseOptions()
	opts.Spec.Metrics = valkeyv1alpha1.MetricsSpec{Enabled: true}
	opts.Spec.Auth = valkeyv1alpha1.AuthSpec{Enabled: true}
	opts.Spec.TLS = valkeyv1alpha1.TLSSpec{Enabled: true, RequireClientCerts: true}

	c := container(MemberStatefulSet(opts), containerExporter)
	if c == nil {
		t.Fatal("no exporter container")
	}

	pw, ok := envByName(c)["REDIS_PASSWORD"]
	if !ok {
		t.Fatal("the exporter has no REDIS_PASSWORD, so the check below proves nothing")
	}
	if pw.Value != "" || pw.ValueFrom == nil || pw.ValueFrom.SecretKeyRef == nil {
		t.Errorf("REDIS_PASSWORD = %+v, want a secretKeyRef and no literal", pw)
	}

	values := append([]string{}, c.Command...)
	values = append(values, c.Args...)
	for _, e := range c.Env {
		values = append(values, e.Value)
	}
	for _, value := range values {
		for _, canary := range secretCanaries() {
			if strings.Contains(value, canary) {
				t.Errorf("exporter value %q carries a secret", value)
			}
		}
	}
}

func TestMetadataCheckCoversEveryWorkloadAndService(t *testing.T) {
	// Without this the test above would pass whatever the walk skipped. A canary put into the free
	// form input has to be found in every object the builders return, so a metadata field the
	// check does not reach shows up as a missing location here.
	metas := builtMetadata(t,
		map[string]string{"auth": instanceCanary},
		map[string]string{"note": instanceCanary},
	)

	// Only the member pod template takes annotations, every other location takes labels alone.
	want := map[string][]string{
		metaStatefulSet:         {"labels[auth]"},
		metaStatefulSetTemplate: {"annotations[note]", "labels[auth]"},
		metaStatefulSetClaim:    {"labels[auth]"},
		metaHeadless:            {"labels[auth]"},
		metaClient:              {"labels[auth]"},
		metaRead:                {"labels[auth]"},
		metaSentinel:            {"labels[auth]"},
		metaMetrics:             {"labels[auth]"},
		metaCronJob:             {"labels[auth]"},
		metaCronJobTemplate:     {"labels[auth]"},
		metaCronJobPod:          {"labels[auth]"},
		metaSnapshot:            {"labels[auth]"},
		metaSnapshotPod:         {"labels[auth]"},
	}

	for where := range metas {
		if _, ok := want[where]; !ok {
			t.Errorf("location %q is built but not listed in this test", where)
		}
	}

	for where, wantFound := range want {
		t.Run(where, func(t *testing.T) {
			meta, ok := metas[where]
			if !ok {
				t.Fatalf("location %q is listed but not built", where)
			}

			got := metadataLeaks(meta, secretCanaries())
			if !slices.Equal(got, wantFound) {
				t.Errorf("metadataLeaks() = %v, want %v", got, wantFound)
			}
		})
	}
}

func TestACLRulesStayOutOfEveryObject(t *testing.T) {
	// ACLRules feeds ACL SETUSER on the running members. It returns a slice and no builder in the
	// package turns it into an object, so a rule list holding the password cannot reach one.
	// This asserts the rules do carry the credential, which is what makes the AST check below
	// necessary: a future builder that persisted them would persist a clear text password.
	rules := ACLRules(ACLUser{
		Name: "app", Password: userCanary, Enabled: true, KeyPatterns: []string{"app:*"},
	})

	if !slices.Contains(rules, ">"+userCanary) {
		t.Fatalf("ACLRules() = %v, want the clear password rule", rules)
	}
	if slices.Contains(rules, userCanary) {
		t.Error("ACLRules() carries the password without the > prefix, so SETUSER would read it as a rule name")
	}
}

// packageLevel names the references found outside any function: a package level var, const or
// type declaration.
const packageLevel = "package level"

// configMapReferences lists every place in a file that names a ConfigMap, as "file:declaration".
// It records each SelectorExpr called ConfigMap wherever it sits: a composite literal, new(),
// a var or parameter type, a return type, a package level var, or an apply configuration call
// such as corev1ac.ConfigMap(name, namespace). ConfigMapVolumeSource and the other longer names
// are different identifiers and stay out. A declaration appears once however often it names one.
func configMapReferences(fileName string, file *ast.File) []string {
	seen := map[string]bool{}

	for _, decl := range file.Decls {
		owner := packageLevel
		if fn, ok := decl.(*ast.FuncDecl); ok {
			owner = fn.Name.Name
		}

		ast.Inspect(decl, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "ConfigMap" {
				seen[fileName+":"+owner] = true
			}
			return true
		})
	}

	found := make([]string, 0, len(seen))
	for reference := range seen {
		found = append(found, reference)
	}
	sort.Strings(found)

	return found
}

func TestConfigMapReferencesSeesEveryShape(t *testing.T) {
	// The check below is only as good as this scan. Each source here is one way a second
	// ConfigMap builder can be written, and the scan has to see all of them.
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "composite literal in a function",
			src:  "func build() any { return corev1.ConfigMap{} }",
			want: []string{"x.go:build"},
		},
		{
			name: "address of a composite literal",
			src:  "func build() any { return &corev1.ConfigMap{} }",
			want: []string{"x.go:build"},
		},
		{
			name: "new",
			src:  "func build() any { return new(corev1.ConfigMap) }",
			want: []string{"x.go:build"},
		},
		{
			name: "var declaration in a function",
			src:  "func build() any { var cm corev1.ConfigMap; return cm }",
			want: []string{"x.go:build"},
		},
		{
			name: "return type",
			src:  "func build() *corev1.ConfigMap { return nil }",
			want: []string{"x.go:build"},
		},
		{
			name: "package level var",
			src:  "var shared = corev1.ConfigMap{}",
			want: []string{"x.go:" + packageLevel},
		},
		{
			name: "apply configuration call",
			src:  "func build() any { return corev1ac.ConfigMap(\"a\", \"b\") }",
			want: []string{"x.go:build"},
		},
		{
			name: "method",
			src:  "func (o options) build() any { return new(corev1.ConfigMap) }",
			want: []string{"x.go:build"},
		},
		{
			name: "two shapes in one function count once",
			src:  "func build() *corev1.ConfigMap { return new(corev1.ConfigMap) }",
			want: []string{"x.go:build"},
		},
		{
			name: "two functions",
			src:  "func a() any { return new(corev1.ConfigMap) }\nfunc b() any { return new(corev1.ConfigMap) }",
			want: []string{"x.go:a", "x.go:b"},
		},
		{
			name: "volume source is not a ConfigMap",
			src:  "func build() any { return corev1.ConfigMapVolumeSource{} }",
			want: []string{},
		},
		{
			name: "no ConfigMap",
			src:  "func build() any { return corev1.Secret{} }",
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package valkey\n\n"+tt.src+"\n", parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			got := configMapReferences("x.go", file)
			if !slices.Equal(got, tt.want) {
				t.Errorf("configMapReferences() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOnlyTheScriptsConfigMapIsBuilt(t *testing.T) {
	// A new ConfigMap builder is a new place a credential can leak. This fails when one appears,
	// so its author has to add it to the checks above instead of shipping it unchecked.
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}

	var references []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		references = append(references, configMapReferences(name, file)...)
	}

	want := []string{"backup.go:ScriptsConfigMap"}
	if !slices.Equal(references, want) {
		t.Errorf("ConfigMap references = %v, want %v: cover the new one in secrets_leak_test.go", references, want)
	}
}
