package app

import (
	"slices"
	"testing"

	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

func TestProviderKindGroupingAndOrder(t *testing.T) {
	specs := []*providerv1.Spec{
		{Name: "alibaba", DisplayName: "Alibaba Cloud"},
		{Name: "acp-agent", DisplayName: "ACP agent"},
		{Name: "openrouter", DisplayName: "OpenRouter", Aggregator: true},
		{Name: "openai", DisplayName: "OpenAI"},
		{Name: "anthropic", DisplayName: "Anthropic"},
		{Name: "gemini", DisplayName: "Google Gemini", DetectedOrigin: providerv1.Origin_ORIGIN_ENVIRONMENT},
		{Name: "ollama", DisplayName: "Ollama", Local: true},
	}

	sortSpecs(specs)

	got := make([]string, len(specs))
	groups := make([]string, len(specs))
	for i, s := range specs {
		got[i] = s.GetName()
		_, groups[i] = kindGroup(s)
	}

	wantOrder := []string{"gemini", "anthropic", "openai", "openrouter", "acp-agent", "alibaba", "ollama"}
	if !slices.Equal(got, wantOrder) {
		t.Fatalf("sorted order = %v, want %v", got, wantOrder)
	}
	wantGroups := []string{"Found on this computer", "Popular", "Popular", "Popular", "Online", "Online", "Self-hosted"}
	if !slices.Equal(groups, wantGroups) {
		t.Fatalf("groups = %v, want %v", groups, wantGroups)
	}
}
