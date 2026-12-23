package provider_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestRemedyText verifies round-trip parsing of remedy strings and rejection of invalid syntax.
func TestRemedyText(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, text := range []string{provider.RemedyDrop, provider.RemedyOn, provider.RemedyOff, provider.Rename("max_completion_tokens"),
		provider.UseValue(1.0), provider.UseValue("auto"), provider.OneOf("low", "high"), provider.Until(at)} {
		remedy := provider.RemedyOf("field", text)
		if remedy.Kind == "" || remedy.String() != text {
			t.Errorf("%q reads back as %+v, written %q", text, remedy, remedy.String())
		}
	}
	for _, text := range []string{"", "rewrite", "rename:", "value:{not json", "oneof:", "until:soon"} {
		if remedy := provider.RemedyOf("field", text); remedy.Kind != "" {
			t.Errorf("%q unexpectedly parsed as %+v", text, remedy)
		}
	}
}

// TestRemediesApplied checks that each remedy kind transforms nested request body fields consistently.
func TestRemediesApplied(t *testing.T) {
	cases := []struct {
		name          string
		field, remedy string
		body, want    map[string]any
	}{
		{"drop", "temperature", provider.RemedyDrop, map[string]any{"temperature": 0.5, "model": "model-a"}, map[string]any{"model": "model-a"}},
		{"rename", "max_tokens", provider.Rename("max_completion_tokens"), map[string]any{"max_tokens": 100},
			map[string]any{"max_completion_tokens": 100}},
		{"nested rename", "max_tokens", provider.Rename("generationConfig.maxOutputTokens"), map[string]any{"max_tokens": 100},
			map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 100}}},
		{"value", "reasoning.effort", provider.UseValue("low"), map[string]any{"reasoning": map[string]any{"effort": "minimal"}},
			map[string]any{"reasoning": map[string]any{"effort": "low"}}},
		{"oneof clamp", "reasoning_effort", provider.OneOf("low", "medium", "high"), map[string]any{"reasoning_effort": "max"},
			map[string]any{"reasoning_effort": "high"}},
		{"oneof without match", "service_tier", provider.OneOf("auto", "default"), map[string]any{"service_tier": "flex"},
			map[string]any{}},
		{"on drops disabled form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "disabled"}}, map[string]any{}},
		{"on keeps enabled form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "adaptive"}},
			map[string]any{"thinking": map[string]any{"type": "adaptive"}}},
		{"off", "thinking", provider.RemedyOff, map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 4000}},
			map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"until future timestamp", "service_tier", provider.Until(time.Now().Add(time.Hour)), map[string]any{"service_tier": "priority"}, map[string]any{}},
		{"until expired timestamp", "service_tier", provider.Until(time.Now().Add(-time.Hour)), map[string]any{"service_tier": "priority"},
			map[string]any{"service_tier": "priority"}},
		{"absent field", "top_k", provider.RemedyDrop, map[string]any{"top_p": 1}, map[string]any{"top_p": 1}},
	}
	for _, c := range cases {
		facts := provider.Facts{ID: "model-a"}
		facts.Refuse(c.field, c.remedy)
		if got := facts.ApplyRefused(c.body); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	facts := provider.Facts{ID: "model-a", Refused: map[string]string{"preserve_thinking": provider.RemedyDrop}}
	if facts.Sends("preserve_thinking") || !facts.Sends("clear_thinking") {
		t.Fatal("Sends did not reflect dropped field")
	}
}

// TestFactsOfTheRoute checks APIMode selection, compaction thresholds, and endpoint path mapping.
func TestFactsOfTheRoute(t *testing.T) {
	responses := provider.Facts{ID: "model-a", APIs: []provider.APIMode{provider.ModeCodexResponses}}
	cases := []struct {
		name                string
		facts               provider.Facts
		configured, current provider.APIMode
		want                provider.APIMode
	}{
		{"configured mode when unknown", provider.Facts{ID: "model-b"}, provider.ModeCodexResponses, provider.ModeChatCompletions,
			provider.ModeCodexResponses},
		{"current mode when unset", provider.Facts{ID: "model-b"}, "", provider.ModeChatCompletions, provider.ModeChatCompletions},
		{"listed mode over unsupported setting", responses, provider.ModeChatCompletions, provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"listed mode over route mode", responses, "", provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"ACP keeps route mode", responses, provider.ModeChatCompletions, provider.ModeACP, provider.ModeACP},
	}
	for _, c := range cases {
		if got := c.facts.API(c.configured, c.current); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	compacting := provider.Facts{ID: "model-a", Window: 1000, CompactAt: 800}
	if got := compacting.StartAt(0.9); got != 0.8 {
		t.Errorf("StartAt(0.9) = %v, want 0.8", got)
	}
	if got := compacting.StartAt(0.5); got != 0.5 {
		t.Errorf("StartAt(0.5) = %v, want 0.5", got)
	}
	if got := (provider.Facts{ID: "model-b"}).StartAt(0.7); got != 0.7 {
		t.Errorf("StartAt(0.7) without provider threshold = %v, want 0.7", got)
	}
	for path, want := range map[string]provider.APIMode{"/v1/chat/completions": provider.ModeChatCompletions, "/responses": provider.ModeCodexResponses,
		"/v1/messages": provider.ModeAnthropicMessages, "/embeddings": ""} {
		if got := provider.APIOfEndpoint(path); got != want {
			t.Errorf("APIOfEndpoint(%q) = %q, want %q", path, got, want)
		}
	}
}
