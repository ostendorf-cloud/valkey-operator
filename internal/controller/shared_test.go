// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

func TestMemberConfigAppendOnlyNeedsAVolume(t *testing.T) {
	// The append only file is how a member survives a restart. On an emptyDir it survives
	// nothing, costs an fsync per write, and shadows a restored snapshot: a member with the AOF
	// on loads that directory and never the dump.
	tests := []struct {
		name        string
		persistence valkeyv1alpha1.PersistenceSpec
		want        string
	}{
		{
			name:        "a volume and the aof asked for",
			persistence: valkeyv1alpha1.PersistenceSpec{Enabled: true, AppendOnly: true},
			want:        "appendonly yes",
		},
		{
			name:        "the aof asked for without a volume",
			persistence: valkeyv1alpha1.PersistenceSpec{AppendOnly: true},
			want:        "appendonly no",
		},
		{
			name:        "a volume without the aof",
			persistence: valkeyv1alpha1.PersistenceSpec{Enabled: true},
			want:        "appendonly no",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := instance{
				Name:      "cache",
				Namespace: "data",
				Topology:  valkey.TopologyStandalone,
				Spec:      valkeyv1alpha1.ValkeyCommonSpec{Persistence: tt.persistence},
			}

			rendered, _ := renderMemberConfig(in, credentials{})
			if !strings.Contains(rendered, tt.want+"\n") {
				t.Errorf("rendered configuration does not contain %q", tt.want)
			}
		})
	}
}
