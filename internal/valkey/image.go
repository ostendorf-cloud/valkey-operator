// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"fmt"
	"strconv"
	"strings"
)

// Default images. Both carry a tag and the digest of the multi platform manifest list, so a pull
// resolves to the same content on linux/amd64 and linux/arm64. Renovate keeps the digest current
// in this file, which is the one place either default is written.
const (
	// DefaultImageRepository is the image the Valkey project publishes.
	DefaultImageRepository = "docker.io/valkey/valkey"
	// DefaultExporterImage is redis_exporter, which supports the Valkey 7, 8 and 9 lines and
	// serves /metrics on PortExporter.
	DefaultExporterImage = "docker.io/oliver006/redis_exporter:v1.100.0@sha256:726d1dfe7f19aba7118541081a4991e367f6e6fda012756ab3cea3a3a9852ea9"
)

// Supported major versions. The CRD pattern already rejects anything else, so this is the second
// line of defence for a client that bypassed validation.
const (
	minMajor = 8
	maxMajor = 9
)

// Image resolves the image a member runs. An explicit override wins untouched, including its tag,
// because a mirror or a private registry is the reason to set it.
func Image(version, override string) string {
	if override != "" {
		return override
	}
	return DefaultImageRepository + ":" + version
}

// ExporterImage resolves the exporter sidecar image.
func ExporterImage(override string) string {
	if override != "" {
		return override
	}
	return DefaultExporterImage
}

// ValidateVersion reports whether a version string is one this operator supports. The CRD enforces
// the same range through a pattern; this exists so a reconciler never renders a StatefulSet for a
// version it cannot manage, however the resource got created.
func ValidateVersion(version string) error {
	major, _, err := parseVersion(version)
	if err != nil {
		return err
	}
	if major < minMajor || major > maxMajor {
		return fmt.Errorf("valkey %s is not supported, this operator manages the %d and %d lines", version, minMajor, maxMajor)
	}
	return nil
}

// CompareVersions reports whether want is newer than, equal to or older than have, as 1, 0 and -1.
// A patch level is compared when both sides carry one; a missing patch counts as zero.
func CompareVersions(a, b string) (int, error) {
	majorA, minorA, patchA, err := parseVersionFull(a)
	if err != nil {
		return 0, err
	}
	majorB, minorB, patchB, err := parseVersionFull(b)
	if err != nil {
		return 0, err
	}
	for _, pair := range [][2]int{{majorA, majorB}, {minorA, minorB}, {patchA, patchB}} {
		if pair[0] != pair[1] {
			if pair[0] > pair[1] {
				return 1, nil
			}
			return -1, nil
		}
	}
	return 0, nil
}

// IsDowngrade reports whether moving from have to want lowers the version. Valkey does not support
// starting an older binary on a newer data directory, so a reconciler refuses rather than
// corrupting the data.
//
// want is compared at its own precision, because that is what a spec means: 9.1 names the series
// and every patch in it satisfies it, so a member running 9.1.2 is not being downgraded by it.
// Comparing in full would read the unnamed patch as zero and refuse every instance whose image tag
// has moved on. A spec that names a patch is compared in full.
func IsDowngrade(have, want string) (bool, error) {
	wantMajor, wantMinor, wantPatch, err := parseVersionFull(want)
	if err != nil {
		return false, err
	}
	haveMajor, haveMinor, havePatch, err := parseVersionFull(have)
	if err != nil {
		return false, err
	}

	pairs := [][2]int{{wantMajor, haveMajor}, {wantMinor, haveMinor}}
	if specifiesPatch(want) {
		pairs = append(pairs, [2]int{wantPatch, havePatch})
	}

	for _, pair := range pairs {
		if pair[0] != pair[1] {
			return pair[0] < pair[1], nil
		}
	}
	return false, nil
}

// specifiesPatch reports whether a version string names a patch level rather than a series.
func specifiesPatch(version string) bool {
	return strings.Count(strings.TrimSpace(version), ".") == 2
}

func parseVersion(version string) (major, minor int, err error) {
	major, minor, _, err = parseVersionFull(version)
	return major, minor, err
}

func parseVersionFull(version string) (major, minor, patch int, err error) {
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, fmt.Errorf("parse version %q: want major.minor or major.minor.patch", version)
	}

	values := make([]int, 3)
	for i, part := range parts {
		value, convErr := strconv.Atoi(part)
		if convErr != nil || value < 0 {
			return 0, 0, 0, fmt.Errorf("parse version %q: %q is not a version component", version, part)
		}
		values[i] = value
	}

	return values[0], values[1], values[2], nil
}
