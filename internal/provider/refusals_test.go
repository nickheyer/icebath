package provider_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Each remedy reads back as the one written, and text that names none changes nothing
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
			t.Errorf("%q names the remedy %+v", text, remedy)
		}
	}
}

// Every remedy changes a body the one way every wire reads it, at any depth of the field's path
func TestRemediesApplied(t *testing.T) {
	cases := []struct {
		name          string
		field, remedy string
		body, want    map[string]any
	}{
		{"drop", "temperature", provider.RemedyDrop, map[string]any{"temperature": 0.5, "model": "model-a"}, map[string]any{"model": "model-a"}},
		{"rename", "max_tokens", provider.Rename("max_completion_tokens"), map[string]any{"max_tokens": 100},
			map[string]any{"max_completion_tokens": 100}},
		{"rename into a table", "max_tokens", provider.Rename("generationConfig.maxOutputTokens"), map[string]any{"max_tokens": 100},
			map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 100}}},
		{"value", "reasoning.effort", provider.UseValue("low"), map[string]any{"reasoning": map[string]any{"effort": "minimal"}},
			map[string]any{"reasoning": map[string]any{"effort": "low"}}},
		{"one of", "reasoning_effort", provider.OneOf("low", "medium", "high"), map[string]any{"reasoning_effort": "max"},
			map[string]any{"reasoning_effort": "high"}},
		{"one of with nothing to stand in", "service_tier", provider.OneOf("auto", "default"), map[string]any{"service_tier": "flex"},
			map[string]any{}},
		{"on drops an off form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "disabled"}}, map[string]any{}},
		{"on keeps an on form", "thinking", provider.RemedyOn, map[string]any{"thinking": map[string]any{"type": "adaptive"}},
			map[string]any{"thinking": map[string]any{"type": "adaptive"}}},
		{"off", "thinking", provider.RemedyOff, map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 4000}},
			map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"until a later time", "service_tier", provider.Until(time.Now().Add(time.Hour)), map[string]any{"service_tier": "priority"}, map[string]any{}},
		{"until a time that passed", "service_tier", provider.Until(time.Now().Add(-time.Hour)), map[string]any{"service_tier": "priority"},
			map[string]any{"service_tier": "priority"}},
		{"a field the body lacks", "top_k", provider.RemedyDrop, map[string]any{"top_p": 1}, map[string]any{"top_p": 1}},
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
		t.Fatal("what a refusal taught about sending a field is read wrongly")
	}
}

// The API a model takes, the window share its provider compacts at, and an API a listing names by its path
func TestFactsOfTheRoute(t *testing.T) {
	responses := provider.Facts{ID: "model-a", APIs: []provider.APIMode{provider.ModeCodexResponses}}
	cases := []struct {
		name                string
		facts               provider.Facts
		configured, current provider.APIMode
		want                provider.APIMode
	}{
		{"the setting where no source says", provider.Facts{ID: "model-b"}, provider.ModeCodexResponses, provider.ModeChatCompletions,
			provider.ModeCodexResponses},
		{"the route's where nothing says", provider.Facts{ID: "model-b"}, "", provider.ModeChatCompletions, provider.ModeChatCompletions},
		{"the listed one over a setting it lacks", responses, provider.ModeChatCompletions, provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"the listed one over the route's", responses, "", provider.ModeChatCompletions, provider.ModeCodexResponses},
		{"a program's own", responses, provider.ModeChatCompletions, provider.ModeACP, provider.ModeACP},
	}
	for _, c := range cases {
		if got := c.facts.API(c.configured, c.current); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	compacting := provider.Facts{ID: "model-a", Window: 1000, CompactAt: 800}
	if got := compacting.StartAt(0.9); got != 0.8 {
		t.Errorf("a provider compacting at 80%% starts the summary at %v", got)
	}
	if got := compacting.StartAt(0.5); got != 0.5 {
		t.Errorf("an earlier share of the profile's is %v", got)
	}
	if got := (provider.Facts{ID: "model-b"}).StartAt(0.7); got != 0.7 {
		t.Errorf("a model whose provider states no share starts at %v", got)
	}
	for path, want := range map[string]provider.APIMode{"/v1/chat/completions": provider.ModeChatCompletions, "/responses": provider.ModeCodexResponses,
		"/v1/messages": provider.ModeAnthropicMessages, "/embeddings": ""} {
		if got := provider.APIOfEndpoint(path); got != want {
			t.Errorf("%s is the API %q, want %q", path, got, want)
		}
	}
}
