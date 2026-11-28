// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import "testing"

// A SENTINEL MASTER reply, as sentinel answers it: a flat array of alternating names and values.
var sentinelMasterReply = []string{
	"name", "cache",
	"ip", "10.1.0.1",
	"port", "6379",
	"flags", "master",
	"num-other-sentinels", "2",
	"quorum", "2",
}

func TestParseSentinelFieldsRejectsAnOddReply(t *testing.T) {
	// Reading an odd reply as pairs shifts every value onto the wrong name, which would hand
	// back a plausible looking primary address that belongs to no member.
	if _, err := ParseSentinelFields([]string{"name", "cache", "ip"}); err == nil {
		t.Error("expected an error for an odd number of fields")
	}
}

func TestParseSentinelFields(t *testing.T) {
	fields, err := ParseSentinelFields(sentinelMasterReply)
	if err != nil {
		t.Fatalf("ParseSentinelFields() unexpected error: %v", err)
	}
	if fields["ip"] != "10.1.0.1" {
		t.Errorf("ip = %q, want 10.1.0.1", fields["ip"])
	}
	if len(fields) != 6 {
		t.Errorf("got %d fields, want 6", len(fields))
	}
}

func TestParseSentinelPrimary(t *testing.T) {
	got, err := ParseSentinelPrimary(sentinelMasterReply)
	if err != nil {
		t.Fatalf("ParseSentinelPrimary() unexpected error: %v", err)
	}

	want := SentinelPrimary{
		Name:              "cache",
		Host:              "10.1.0.1",
		Port:              6379,
		Quorum:            2,
		NumOtherSentinels: 2,
		Flags:             "master",
	}
	if got != want {
		t.Errorf("ParseSentinelPrimary() = %+v, want %+v", got, want)
	}
	if got.Down() {
		t.Error("Down() = true, want false for a healthy primary")
	}
}

func TestParseSentinelPrimaryRejectsAMissingAddress(t *testing.T) {
	tests := map[string][]string{
		"no ip":      {"name", "cache", "port", "6379", "flags", "master"},
		"no port":    {"name", "cache", "ip", "10.1.0.1", "flags", "master"},
		"bad port":   {"name", "cache", "ip", "10.1.0.1", "port", "abc"},
		"odd length": {"name", "cache", "ip"},
	}

	for name, reply := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSentinelPrimary(reply); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}

func TestParseSentinelPrimaryToleratesMissingCounters(t *testing.T) {
	// The counters are informational. Refusing the whole reply over an absent one would make
	// the status worse rather than safer.
	got, err := ParseSentinelPrimary([]string{
		"name", "cache", "ip", "10.1.0.1", "port", "6379", "flags", "master",
	})
	if err != nil {
		t.Fatalf("ParseSentinelPrimary() unexpected error: %v", err)
	}
	if got.Quorum != 0 || got.NumOtherSentinels != 0 {
		t.Errorf("counters = %d/%d, want zeroes", got.Quorum, got.NumOtherSentinels)
	}
	if got.Host != "10.1.0.1" {
		t.Errorf("Host = %q", got.Host)
	}
}

func TestSentinelPrimaryDown(t *testing.T) {
	tests := map[string]bool{
		"master":        false,
		"primary":       false,
		"master,s_down": true,
		"master,o_down": true,
		"s_down":        true,
	}

	for flags, want := range tests {
		t.Run(flags, func(t *testing.T) {
			primary := SentinelPrimary{Flags: flags}
			if got := primary.Down(); got != want {
				t.Errorf("Down() with flags %q = %v, want %v", flags, got, want)
			}
		})
	}
}
