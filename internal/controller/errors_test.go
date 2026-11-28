// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestMaxMemoryFromResources(t *testing.T) {
	// The number Valkey is given has to stay under the number the kernel enforces, with room for
	// the snapshot fork and the replication buffers that the data set does not account for. A
	// member without a limit is given no maxmemory at all: there is nothing to derive it from,
	// and inventing one would cap an instance its author deliberately left uncapped.
	gi := func(value string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(value)}
	}

	tests := []struct {
		name      string
		resources corev1.ResourceRequirements
		want      int64
	}{
		{
			name:      "eight tenths of the limit",
			resources: corev1.ResourceRequirements{Limits: gi("1Gi")},
			want:      1073741824 / 10 * 8,
		},
		{
			name:      "no limit, no maxmemory",
			resources: corev1.ResourceRequirements{Requests: gi("1Gi")},
		},
		{name: "nothing configured"},
		{
			name:      "a limit of zero is not a limit",
			resources: corev1.ResourceRequirements{Limits: gi("0")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := maxMemoryFromResources(tt.resources); got != tt.want {
				t.Errorf("maxMemoryFromResources() = %d, want %d", got, tt.want)
			}
		})
	}
}
