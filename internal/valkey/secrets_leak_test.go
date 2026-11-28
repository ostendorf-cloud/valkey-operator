// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

	check("name", cm.Name)
	for key, value := range cm.Data {
		check("data["+key+"]", key+"\n"+value)
	}
	for key, value := range cm.BinaryData {
		check("binaryData["+key+"]", key+"\n"+string(value))
	}
	for key, value := range cm.Labels {
		check("labels["+key+"]", key+"="+value)
	}
	for key, value := range cm.Annotations {
		check("annotations["+key+"]", key+"="+value)
	}

	sort.Strings(found)
	return found
}

func TestScriptsConfigMapCarriesNoSecretValue(t *testing.T) {
	// The only ConfigMap the package builds. The scripts get their credentials from environment
	// variables that reference a Secret, so no canary may be in what it renders.
	cm, err := ScriptsConfigMap("cache", "data", map[string]string{"app.kubernetes.io/name": "valkey"})
	if err != nil {
		t.Fatalf("ScriptsConfigMap() unexpected error: %v", err)
	}

	if len(cm.Data) == 0 {
		t.Fatal("the ConfigMap is empty, so the check below proves nothing")
	}
	if found := leaksIn(cm, secretCanaries()); len(found) != 0 {
		t.Errorf("secret value in a ConfigMap at %v", found)
	}

	// The scripts must not embed a credential of their own either, whatever it looks like.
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

func TestOnlyTheScriptsConfigMapIsBuilt(t *testing.T) {
	// A new ConfigMap builder is a new place a credential can leak. This fails when one appears,
	// so its author has to add it to the checks above instead of shipping it unchecked.
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}

	var builders []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := lit.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "ConfigMap" {
					return true
				}
				builders = append(builders, name+":"+fn.Name.Name)
				return true
			})
		}
	}

	want := []string{"backup.go:ScriptsConfigMap"}
	if !slices.Equal(builders, want) {
		t.Errorf("ConfigMap builders = %v, want %v: cover the new one in secrets_leak_test.go", builders, want)
	}
}
