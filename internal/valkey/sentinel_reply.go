// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"strconv"
)

// ParseSentinelFields turns the flat reply of a SENTINEL subcommand into its fields.
//
// Sentinel answers with an array of alternating names and values rather than a map, so an odd
// length means the reply was truncated and reading it as pairs would silently shift every value
// onto the wrong name.
func ParseSentinelFields(reply []string) (map[string]string, error) {
	if len(reply)%2 != 0 {
		return nil, fmt.Errorf("parse sentinel reply: %d fields, want an even number of name and value pairs", len(reply))
	}

	fields := make(map[string]string, len(reply)/2)
	// The bound is on i+1 rather than on i: the parity check above already rules out a trailing
	// name without a value, and saying so in the condition keeps the index provably in range
	// instead of relying on that reasoning holding somewhere else.
	for i := 0; i+1 < len(reply); i += 2 {
		fields[reply[i]] = reply[i+1]
	}
	return fields, nil
}

// SentinelPrimary is what sentinel reports about the primary it monitors.
type SentinelPrimary struct {
	// Name of the monitored group.
	Name string
	// Host and Port of the current primary.
	Host string
	Port int
	// Quorum sentinel is configured with.
	Quorum int
	// NumOtherSentinels is how many peers this sentinel sees, so the sentinel itself is one
	// more than this.
	NumOtherSentinels int
	// Flags as sentinel reports them, for example "master" or "master,down".
	Flags string
}

// Down reports whether sentinel considers the primary unavailable.
func (p SentinelPrimary) Down() bool {
	return p.Flags != "" && p.Flags != "master" && p.Flags != "primary"
}

// ParseSentinelPrimary reads a SENTINEL MASTER reply.
func ParseSentinelPrimary(reply []string) (SentinelPrimary, error) {
	fields, err := ParseSentinelFields(reply)
	if err != nil {
		return SentinelPrimary{}, err
	}

	primary := SentinelPrimary{
		Name:  fields["name"],
		Host:  fields["ip"],
		Flags: fields["flags"],
	}

	if primary.Host == "" {
		return SentinelPrimary{}, fmt.Errorf("parse sentinel reply: no ip field")
	}

	port, err := strconv.Atoi(fields["port"])
	if err != nil {
		return SentinelPrimary{}, fmt.Errorf("parse sentinel reply: port %q: %w", fields["port"], err)
	}
	primary.Port = port

	// Missing counters are reported as zero rather than as an error: they are informational, and
	// refusing the whole reply over one absent field would make the status worse, not better.
	primary.Quorum = atoiOrZero(fields["quorum"])
	primary.NumOtherSentinels = atoiOrZero(fields["num-other-sentinels"])

	return primary, nil
}
