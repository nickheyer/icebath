package provider_test

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The cases of alpha's reasoning_config_test.go, on the rule of the per-model efforts, and the loose match beyond them
func TestPerModelEfforts(t *testing.T) {
	for _, value := range []any{"", "   ", "\t", "\n", "bogus", "very-high", "0", "off", "true", "default", nil, true, "thinking",
		map[string]any{"enabled": true}, map[string]any{"effort": 0}} {
		if effort, ok := provider.ParseEffort(value); ok {
			t.Errorf("%#v parsed as %q", value, effort)
		}
	}
	for value, want := range map[any]string{"none": "none", false: "none", " HIGH ": "high", "ultra": "ultra", "disabled": "none",
		"minimal": "minimal"} {
		if effort, ok := provider.ParseEffort(value); !ok || effort != want {
			t.Errorf("%#v parsed as %q, want %q", value, effort, want)
		}
	}
	if effort, ok := provider.ParseEffort(map[string]any{"enabled": true, "effort": "thinking"}); !ok || effort != "thinking" {
		t.Errorf("a tier of the provider's own was %q", effort)
	}
	if effort, ok := provider.ParseEffort(map[string]any{"enabled": false, "effort": "low"}); !ok || effort != "none" {
		t.Errorf("an entry turned off was %q", effort)
	}

	cases := []struct {
		model     string
		overrides map[string]any
		order     []string
		want      string
	}{
		{"claude-opus-4.5", map[string]any{"claude-opus-4.5": "xhigh"}, nil, "xhigh"},
		{"", map[string]any{"gpt-5": "low"}, nil, ""},
		{"claude-opus-4.5", map[string]any{"claude-opus-4.5": "high", "claude-opus-4-5": "xhigh"}, nil, "high"},
		{"qwen3.6:27b-q4_k_m", map[string]any{"ollama-local/qwen3.6:27b-q4_k_m": "low"}, nil, "low"},
		{"llama3.2:3b", map[string]any{"ollama-local/qwen3.6:27b-q4_k_m": "low"}, nil, ""},
		{"qwen3.6:27b", map[string]any{"qwen3.6:27b": "medium", "ollama-local/qwen3.6:27b": "low"}, nil, "medium"},
		{"x-4.5", map[string]any{"x.4.5": "low"}, nil, "low"},
		{"openrouter/anthropic/x-4", map[string]any{"anthropic/x-4": "max"}, nil, "max"},
		{"qwen3", map[string]any{"b-relay/qwen3": "low", "a-relay/qwen3": "high"}, []string{"b-relay/qwen3", "a-relay/qwen3"}, "low"},
		{"qwen3", map[string]any{"b-relay/qwen3": "bogus", "a-relay/qwen3": "high"}, []string{"b-relay/qwen3", "a-relay/qwen3"}, "high"},
		{"gpt-5", map[string]any{"gpt-5": "turbo-max"}, nil, ""},
		{"my-relay/lumo-max", map[string]any{"lumo-max": map[string]any{"enabled": true, "effort": "fast"}}, nil, "fast"},
		{"claude-opus-4-5", map[string]any{"anthropic/claude-opus-4.5": "xhigh"}, nil, "xhigh"},
		{"openai/gpt-5", map[string]any{"gpt-5": "low"}, nil, "low"},
		{"claude-opus-4.5", map[string]any{"claude-opus-4.5": "xhigh", "gemini-flash": "medium"}, nil, "xhigh"},
		{"gemini-flash", map[string]any{"claude-opus-4.5": "xhigh", "gemini-flash": "medium"}, nil, "medium"},
		{"gpt-5", map[string]any{"claude-opus-4.5": "xhigh"}, nil, ""},
		// Beyond alpha: case, and a date stamp after the id
		{"Claude-Opus-4.5", map[string]any{"claude-opus-4-5": "low"}, nil, "low"},
		{"claude-opus-4-5-20251101", map[string]any{"anthropic/claude-opus-4.5": "max"}, nil, "max"},
		{"gpt-5", map[string]any{"GPT-5@2025-08-07": "minimal"}, nil, "minimal"},
		{"claude-opus-4.5", map[string]any{"CLAUDE-OPUS-4.5": "high", "claude-opus-4-5": "xhigh"}, nil, "xhigh"},
	}
	for _, c := range cases {
		effort, ok := provider.Overridden(c.model, c.overrides, c.order)
		if effort != c.want || ok != (c.want != "") {
			t.Errorf("%q over %v = %q %v, want %q", c.model, c.overrides, effort, ok, c.want)
		}
	}
}
