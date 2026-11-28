// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import "testing"

func TestImage(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		override string
		want     string
	}{
		{
			name:    "version selects the official image",
			version: "9.1",
			want:    "docker.io/valkey/valkey:9.1",
		},
		{
			name:     "an override wins including its tag",
			version:  "9.1",
			override: "registry.internal/mirror/valkey:9.1-custom",
			want:     "registry.internal/mirror/valkey:9.1-custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Image(tt.version, tt.override); got != tt.want {
				t.Errorf("Image(%q, %q) = %q, want %q", tt.version, tt.override, got, tt.want)
			}
		})
	}
}

func TestExporterImage(t *testing.T) {
	if got := ExporterImage(""); got != DefaultExporterImage {
		t.Errorf("ExporterImage(\"\") = %q, want %q", got, DefaultExporterImage)
	}
	if got := ExporterImage("quay.io/x/y:1"); got != "quay.io/x/y:1" {
		t.Errorf("ExporterImage() ignored the override, got %q", got)
	}
}

func TestValidateVersion(t *testing.T) {
	tests := []struct {
		version string
		wantErr bool
	}{
		{version: "8.0", wantErr: false},
		{version: "8.1.3", wantErr: false},
		{version: "9.0", wantErr: false},
		{version: "9.2.1", wantErr: false},
		{version: "7.2", wantErr: true},
		{version: "10.0", wantErr: true},
		{version: "9", wantErr: true},
		{version: "", wantErr: true},
		{version: "9.x", wantErr: true},
		{version: "9.1.2.3", wantErr: true},
		{version: "-9.1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			err := ValidateVersion(tt.version)
			if tt.wantErr != (err != nil) {
				t.Errorf("ValidateVersion(%q) error = %v, wantErr %v", tt.version, err, tt.wantErr)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{a: "9.1", b: "9.1", want: 0},
		{a: "9.1.0", b: "9.1", want: 0},
		{a: "9.2", b: "9.1", want: 1},
		{a: "9.1", b: "9.2", want: -1},
		{a: "9.0", b: "8.9", want: 1},
		{a: "9.1.2", b: "9.1.1", want: 1},
		{a: "9.1.1", b: "9.1.2", want: -1},
		// Numeric, not lexicographic: "9.10" is newer than "9.9".
		{a: "9.10", b: "9.9", want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.a+" vs "+tt.b, func(t *testing.T) {
			got, err := CompareVersions(tt.a, tt.b)
			if err != nil {
				t.Fatalf("CompareVersions(%q, %q) unexpected error: %v", tt.a, tt.b, err)
			}
			if got != tt.want {
				t.Errorf("CompareVersions(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestCompareVersionsRejectsGarbage(t *testing.T) {
	if _, err := CompareVersions("9.1", "nine"); err == nil {
		t.Error("expected an error for an unparsable version")
	}
}

func TestIsDowngrade(t *testing.T) {
	tests := []struct {
		have, want string
		downgrade  bool
	}{
		{have: "9.1", want: "9.2", downgrade: false},
		{have: "9.1", want: "9.1", downgrade: false},
		{have: "9.2", want: "9.1", downgrade: true},
		{have: "9.0", want: "8.1", downgrade: true},
		{have: "9.9", want: "9.10", downgrade: false},
		// A spec names a series: the 9.1 image tag resolves to whatever patch is current, so a
		// member reporting 9.1.2 is running exactly what the spec asked for.
		{have: "9.1.2", want: "9.1", downgrade: false},
		{have: "9.1.2", want: "9.2", downgrade: false},
		{have: "9.1.2", want: "9.0", downgrade: true},
		{have: "9.1.2", want: "8.1", downgrade: true},
		// A spec that names a patch is held to it.
		{have: "9.1.2", want: "9.1.1", downgrade: true},
		{have: "9.1.2", want: "9.1.2", downgrade: false},
		{have: "9.1.2", want: "9.1.3", downgrade: false},
		{have: "9.1", want: "9.1.2", downgrade: false},
	}

	for _, tt := range tests {
		t.Run(tt.have+" to "+tt.want, func(t *testing.T) {
			got, err := IsDowngrade(tt.have, tt.want)
			if err != nil {
				t.Fatalf("IsDowngrade() unexpected error: %v", err)
			}
			if got != tt.downgrade {
				t.Errorf("IsDowngrade(%q, %q) = %v, want %v", tt.have, tt.want, got, tt.downgrade)
			}
		})
	}
}
