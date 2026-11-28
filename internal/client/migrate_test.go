// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"
)

// migrateSeen returns the MIGRATE command the fake server received.
func migrateSeen(t *testing.T, server *fakeServer) []string {
	t.Helper()

	for _, cmd := range server.received() {
		if cmd[0] == "MIGRATE" {
			return cmd
		}
	}
	t.Fatal("the server received no MIGRATE")
	return nil
}

func TestMigrateKeysAuthenticatesTheDestination(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		// auth is the authentication part of the command, between the timeout and KEYS.
		auth []string
	}{
		{
			name: "a user and a password",
			opts: Options{Username: "admin", Password: "pw"},
			auth: []string{"AUTH2", "admin", "pw"},
		},
		{
			name: "a password alone",
			opts: Options{Password: "pw"},
			auth: []string{"AUTH", "pw"},
		},
		{
			name: "no credentials",
			opts: Options{},
			auth: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeServer(t)
			c := server.connect(t, tt.opts)

			if err := c.MigrateKeys(context.Background(), "10.1.0.2", 6379, []string{"a", "b"}); err != nil {
				t.Fatalf("MigrateKeys() = %v", err)
			}

			got := migrateSeen(t, server)
			// MIGRATE host port "" 0 timeout, then the authentication, then KEYS and the keys.
			const fixed = 6
			want := slices.Concat(got[:fixed], tt.auth, []string{"KEYS", "a", "b"})
			if !slices.Equal(got, want) {
				t.Errorf("MIGRATE = %q, want the authentication %q before KEYS", got, tt.auth)
			}
		})
	}
}

func TestMigrateKeysTimeoutIsShorterThanTheDeadline(t *testing.T) {
	// The server side timeout bounds the connection to the destination. When it equals the client
	// deadline, a slow destination is reported as a lost connection instead of a MIGRATE error.
	deadline := 2 * time.Second
	server := newFakeServer(t)
	c := server.connect(t, Options{Timeout: deadline})

	if err := c.MigrateKeys(context.Background(), "10.1.0.2", 6379, []string{"a"}); err != nil {
		t.Fatalf("MigrateKeys() = %v", err)
	}

	got := migrateSeen(t, server)
	millis, err := strconv.Atoi(got[5])
	if err != nil {
		t.Fatalf("MIGRATE timeout %q is not a number: %v", got[5], err)
	}
	if time.Duration(millis)*time.Millisecond >= deadline {
		t.Errorf("MIGRATE timeout = %dms, want less than the client deadline %s", millis, deadline)
	}
	if millis <= 0 {
		t.Errorf("MIGRATE timeout = %dms, want a positive value", millis)
	}
}

func TestMigrateTimeoutMillis(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    int
	}{
		{name: "the default", timeout: 5 * time.Second, want: 4000},
		{name: "one second", timeout: time.Second, want: 800},
		{name: "never zero", timeout: time.Millisecond, want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := migrateTimeoutMillis(tt.timeout); got != tt.want {
				t.Errorf("migrateTimeoutMillis(%s) = %d, want %d", tt.timeout, got, tt.want)
			}
		})
	}
}
