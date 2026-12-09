package app

import (
	"slices"
	"testing"

	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

func TestProviderKindGroupingAndOrder(t *testing.T) {
	specs := []*providerv1.Spec{
		{Name: "cloud-a", DisplayName: "Cloud A"},
		{Name: "acp-agent", DisplayName: "ACP agent"},
		{Name: "router-a", DisplayName: "Router A", Aggregator: true, Rank: 4},
		{Name: "vendor-b", DisplayName: "Vendor B", Rank: 2},
		{Name: "vendor-a", DisplayName: "Vendor A", Rank: 1},
		{Name: "vendor-c", DisplayName: "Vendor C", DetectedOrigin: providerv1.Origin_ORIGIN_ENVIRONMENT, Rank: 3},
		{Name: "local-a", DisplayName: "Local A", Local: true},
	}

	sortSpecs(specs)

	got := make([]string, len(specs))
	groups := make([]string, len(specs))
	for i, s := range specs {
		got[i] = s.GetName()
		_, groups[i] = kindGroup(s)
	}

	wantOrder := []string{"vendor-c", "vendor-a", "vendor-b", "router-a", "acp-agent", "cloud-a", "local-a"}
	if !slices.Equal(got, wantOrder) {
		t.Fatalf("sorted order = %v, want %v", got, wantOrder)
	}
	wantGroups := []string{"Found on this computer", "Popular", "Popular", "Popular", "Online", "Online", "Self-hosted"}
	if !slices.Equal(groups, wantGroups) {
		t.Fatalf("groups = %v, want %v", groups, wantGroups)
	}
}
