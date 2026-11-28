// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"strings"
	"testing"
)

func TestErrorsKeepCredentialsOut(t *testing.T) {
	// The reply names the rule it refused, word for word, the way a server does when it rejects a
	// modifier. Whatever the caller sent as a credential must not come back inside the error.
	const secret = "hunter2-correct-horse"

	tests := []struct {
		name string
		run  func(ctx context.Context, c *Client) error
		// reply is the raw RESP error the fake server sends.
		reply string
	}{
		{
			name: "acl setuser quoting a password rule",
			run: func(ctx context.Context, c *Client) error {
				return c.ACLSetUser(ctx, "app", []string{"on", ">" + secret, "+@read"})
			},
			reply: "-ERR Error in ACL SETUSER modifier '>" + secret + "': Syntax error\r\n",
		},
		{
			name: "acl setuser quoting a hash rule",
			run: func(ctx context.Context, c *Client) error {
				return c.ACLSetUser(ctx, "app", []string{"#" + secret})
			},
			reply: "-ERR Error in ACL SETUSER modifier '#" + secret + "': The password hash must be exactly 64 characters\r\n",
		},
		{
			name: "migrate quoting its arguments",
			run: func(ctx context.Context, c *Client) error {
				return c.MigrateKeys(ctx, "10.1.0.2", 6379, []string{"a"})
			},
			reply: "-ERR MIGRATE failed for " + secret + "\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeServer(t)
			c := server.connect(t, Options{Username: "admin", Password: secret})
			server.respond(func([]string) string { return tt.reply })

			err := tt.run(context.Background(), c)

			if err == nil {
				t.Fatal("the command succeeded, want the server refusal")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error carries credential material: %q", err.Error())
			}
		})
	}
}

func TestErrorsKeepServerTextForOtherCommands(t *testing.T) {
	// Withholding is for the commands that carry credentials. A refusal of any other command keeps
	// the server text, which is what makes it diagnosable.
	server := newFakeServer(t)
	c := server.connect(t, Options{})
	server.respond(func([]string) string { return "-LOADING Valkey is loading the dataset in memory\r\n" })

	err := c.Ping(context.Background())

	if err == nil {
		t.Fatal("Ping() succeeded, want the server refusal")
	}
	if !strings.Contains(err.Error(), "loading the dataset") {
		t.Errorf("error = %q, want the server text", err.Error())
	}
}

func TestCarriesCredentials(t *testing.T) {
	tests := []struct {
		name   string
		tokens []string
		want   bool
	}{
		{name: "acl setuser", tokens: []string{"ACL", "SETUSER", "app", "on"}, want: true},
		{name: "migrate", tokens: []string{"MIGRATE", "h", "1"}, want: true},
		{name: "auth", tokens: []string{"AUTH", "pw"}, want: true},
		{name: "config set requirepass", tokens: []string{"CONFIG", "SET", "requirepass", "pw"}, want: true},
		{name: "config set masterauth in any case", tokens: []string{"CONFIG", "SET", "MasterAuth", "pw"}, want: true},
		{name: "config set maxmemory", tokens: []string{"CONFIG", "SET", "maxmemory", "1"}, want: false},
		{name: "acl deluser", tokens: []string{"ACL", "DELUSER", "app"}, want: false},
		{name: "ping", tokens: []string{"PING"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := carriesCredentials(tt.tokens); got != tt.want {
				t.Errorf("carriesCredentials(%q) = %v, want %v", tt.tokens, got, tt.want)
			}
		})
	}
}
