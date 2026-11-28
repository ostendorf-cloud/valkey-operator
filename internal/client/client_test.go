// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func TestStripVerbatimFormat(t *testing.T) {
	// The marker a RESP3 verbatim string carries. Left in place it hides the first line of the
	// reply: cluster_state becomes a field called txt, and the first node of CLUSTER NODES
	// grows a prefixed id that matches nothing. Every later line parses either way, so the only
	// thing that shows is a cluster that is complete and never reported as such.
	tests := []struct {
		name  string
		reply string
		want  string
	}{
		{
			name:  "cluster info keeps its first field",
			reply: "txt:cluster_state:ok\ncluster_slots_assigned:16384\n",
			want:  "cluster_state:ok\ncluster_slots_assigned:16384\n",
		},
		{
			name:  "cluster nodes keeps the id of its first node",
			reply: "txt:07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 0-5460\n",
			want:  "07c37df 10.1.0.1:6379@16379 myself,master - 0 1 1 connected 0-5460\n",
		},
		{
			name:  "another format marker",
			reply: "mkd:# Replication\nrole:master\n",
			want:  "# Replication\nrole:master\n",
		},
		{
			name:  "a reply without a marker is untouched",
			reply: "cluster_state:ok\n",
			want:  "cluster_state:ok\n",
		},
		{
			name:  "an info reply without a marker is untouched",
			reply: "# Replication\nrole:master\n",
			want:  "# Replication\nrole:master\n",
		},
		{
			name:  "a marker is three lower case letters, not any text before a colon",
			reply: "db0:keys=3,expires=0\n",
			want:  "db0:keys=3,expires=0\n",
		},
		{name: "empty", reply: "", want: ""},
		{name: "shorter than a marker", reply: "ok", want: "ok"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripVerbatimFormat(tt.reply); got != tt.want {
				t.Errorf("stripVerbatimFormat(%q) = %q, want %q", tt.reply, got, tt.want)
			}
		})
	}
}

func TestClient_FormatKeepsThePasswordOut(t *testing.T) {
	t.Parallel()

	// The client keeps the password to authenticate the destination of a MIGRATE. A log call or
	// an error that formats the client must not carry it along.
	const password = "s3cret-pass-word"
	c := Client{address: "valkey-0.valkey:6379", username: "operator", password: password}

	tests := []struct {
		name   string
		format string
		value  any
	}{
		{name: "pointer with v", format: "%v", value: &c},
		{name: "pointer with plus v", format: "%+v", value: &c},
		{name: "pointer with sharp v", format: "%#v", value: &c},
		{name: "pointer with s", format: "%s", value: &c},
		{name: "value with v", format: "%v", value: c},
		{name: "value with plus v", format: "%+v", value: c},
		{name: "value with sharp v", format: "%#v", value: c},
		{name: "value with s", format: "%s", value: c},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := fmt.Sprintf(tt.format, tt.value)
			if strings.Contains(got, password) {
				t.Errorf("Sprintf(%q) = %q, want it without the password", tt.format, got)
			}
			if !strings.Contains(got, c.address) {
				t.Errorf("Sprintf(%q) = %q, want the address %q", tt.format, got, c.address)
			}
		})
	}
}

func TestNewRejectsAnEmptyHost(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New() accepted an empty host")
	}
}

func TestNewGivesUpOnAHostThatNeverAnswers(t *testing.T) {
	// The command timeout only applies once a connection exists, so the connect needs a
	// deadline of its own. A reconciler runs one pass at a time: a dial that never finishes
	// does not fail a pass, it stops every later one from ever starting.
	timeout := 300 * time.Millisecond

	// TEST-NET-1, reserved for documentation and routed nowhere.
	start := time.Now()
	_, err := New(Options{Host: "192.0.2.1", Port: valkey.PortClient, Timeout: timeout})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("New() returned a client for an address that answers nothing")
	}
	// Generous against a slow machine, and still far below the minutes a connect without a
	// deadline can take.
	if limit := 10 * time.Second; elapsed > limit {
		t.Errorf("New() took %s, want it to give up within %s", elapsed, limit)
	}
}
