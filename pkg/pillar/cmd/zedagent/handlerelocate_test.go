// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package zedagent

import (
	"strings"
	"testing"

	uuid "github.com/satori/go.uuid"

	"github.com/lf-edge/eve/pkg/pillar/types"
)

func TestRelocateClusterBlocker(t *testing.T) {
	clusterID := types.UUIDandVersion{
		UUID: uuid.FromStringOrNil("6ba7b810-9dad-11d1-80b4-00c04fd430c8")}
	tests := []struct {
		name      string
		encc      *types.EdgeNodeClusterConfig
		departing bool
		want      string // substring; "" means not blocked
	}{
		{name: "no cluster config"},
		{name: "cluster config not valid",
			encc: &types.EdgeNodeClusterConfig{Initialized: true}},
		{name: "single-node cluster",
			encc: &types.EdgeNodeClusterConfig{Valid: true, ClusterName: "zks1",
				ClusterID: clusterID},
			want: "delete the cluster first"},
		{name: "multi-node cluster member",
			encc: &types.EdgeNodeClusterConfig{Valid: true, ClusterName: "ha3",
				ClusterID: clusterID, JoinServerIP: []byte{10, 0, 0, 1}},
			want: "delete the cluster first"},
		{name: "departing", departing: true,
			want: "still leaving its cluster"},
		{name: "departing with stale config", departing: true,
			encc: &types.EdgeNodeClusterConfig{Valid: true, ClusterID: clusterID},
			want: "still leaving its cluster"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := relocateClusterBlocker(tt.encc, tt.departing)
			if tt.want == "" {
				if got != "" {
					t.Fatalf("blocked unexpectedly: %q", got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("got %q, want it to contain %q", got, tt.want)
			}
		})
	}
}
