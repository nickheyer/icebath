package provider_test

import (
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

var (
	askHigh = provider.Ask{Set: true, Effort: "high"}
	askOff  = provider.Ask{Set: true, Off: true}
)

// A model no source describes gets no reasoning field unless the request asks, and then the plain form of each wire
func TestReasoningOfAnUnknownModel(t *testing.T) {
	unknown := provider.Facts{ID: "model-a"}
	if got := provider.ChatReasoning(unknown, provider.Ask{}); got != nil {
		t.Fatalf("an unasked request sends %v", got)
	}
	if got := provider.AnthropicThinking(unknown, provider.Ask{}, 1000); len(got) != 0 {
		t.Fatalf("an unasked Anthropic request sends %v", got)
	}
	cases := []struct {
		name string
		got  map[string]any
		want map[string]any
	}{
		{"chat at an effort", provider.ChatReasoning(unknown, askHigh), map[string]any{"reasoning_effort": "high"}},
		{"chat turned off", provider.ChatReasoning(unknown, askOff), map[string]any{"reasoning_effort": "none"}},
		{"Responses at an effort", provider.ResponsesReasoning(unknown, askHigh), map[string]any{"effort": "high"}},
		{"Responses turned off", provider.ResponsesReasoning(unknown, askOff), map[string]any{"effort": "none"}},
		{"a router's object", provider.NestedReasoning(unknown, askHigh), map[string]any{"reasoning": map[string]any{"enabled": true, "effort": "high"}}},
		{"Anthropic at an effort", provider.AnthropicThinking(unknown, askHigh, 1000),
			map[string]any{"thinking": map[string]any{"type": "adaptive", "display": "summarized"}, "output_config": map[string]any{"effort": "high"}}},
		{"Anthropic turned off", provider.AnthropicThinking(unknown, askOff, 1000), map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"Anthropic at an effort its API names otherwise", provider.AnthropicThinking(unknown, provider.Ask{Set: true, Effort: "ultra"}, 1000),
			map[string]any{"thinking": map[string]any{"type": "adaptive", "display": "summarized"}, "output_config": map[string]any{"effort": "max"}}},
		{"Gemini at an effort", provider.GeminiThinking(unknown, askHigh), map[string]any{"includeThoughts": true, "thinkingLevel": "high"}},
		{"Gemini turned off", provider.GeminiThinking(unknown, askOff), map[string]any{"includeThoughts": false, "thinkingBudget": 0}},
	}
	for _, c := range cases {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
	extra, top := provider.ThinkingToggle(unknown, askHigh, true)
	if !reflect.DeepEqual(extra, map[string]any{"thinking": map[string]any{"type": "enabled"}}) ||
		!reflect.DeepEqual(top, map[string]any{"reasoning_effort": "high"}) {
		t.Fatalf("a toggled request at an effort sends %v and %v", extra, top)
	}
}

// What a source states of the model decides the form: no reasoning for one that takes none, the effort moved onto those it takes, no off
// form for one that always reasons, and a budget for one that takes a budget alone
func TestReasoningFromFacts(t *testing.T) {
	none := provider.Facts{ID: "model-a", Reasoning: provider.Reasoning{Known: true}}
	if provider.ChatReasoning(none, askHigh) != nil || provider.GeminiThinking(none, askHigh) != nil || len(provider.AnthropicThinking(none, askHigh, 0)) != 0 {
		t.Fatal("a model that takes no reasoning is sent some")
	}
	levels := provider.Facts{ID: "model-b", Reasoning: provider.Reasoning{Known: true, Takes: true, Efforts: []string{"low", "medium", "high"}}}
	if got := provider.ChatReasoning(levels, provider.Ask{Set: true, Effort: "xhigh"}); !reflect.DeepEqual(got, map[string]any{"reasoning_effort": "high"}) {
		t.Fatalf("xhigh on a model that takes up to high sends %v", got)
	}
	if got := provider.ChatReasoning(levels, askOff); got != nil {
		t.Fatalf("a model whose efforts lack none, with no switch, is turned off with %v", got)
	}
	toggled := levels
	toggled.Reasoning.Toggle = true
	if got := provider.AnthropicThinking(toggled, askOff, 0); !reflect.DeepEqual(got, map[string]any{"thinking": map[string]any{"type": "disabled"}}) {
		t.Fatalf("a model with a switch is turned off with %v", got)
	}
	mandatory := provider.Facts{ID: "model-c", Reasoning: provider.Reasoning{Known: true, Takes: true, Mandatory: true}}
	if got := provider.AnthropicThinking(mandatory, askOff, 0); len(got) != 0 {
		t.Fatalf("a model that always reasons is turned off with %v", got)
	}
	budget := provider.Facts{ID: "model-d", Reasoning: provider.Reasoning{Known: true, Takes: true, Budget: true, Toggle: true}}
	want := map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 16000}, "temperature": 1, "max_tokens": 16000 + 4096}
	if got := provider.AnthropicThinking(budget, askHigh, 1000); !reflect.DeepEqual(got, want) {
		t.Fatalf("a budget model at high sends %v, want %v", got, want)
	}
	if got := provider.GeminiThinking(budget, askHigh); !reflect.DeepEqual(got, map[string]any{"includeThoughts": true, "thinkingBudget": 16000}) {
		t.Fatalf("a budget model on Gemini's API sends %v", got)
	}
	if got := provider.GeminiThinking(budget, askOff); !reflect.DeepEqual(got, map[string]any{"includeThoughts": false, "thinkingBudget": 0}) {
		t.Fatalf("a budget model on Gemini's API is turned off with %v", got)
	}
	lead := provider.Facts{ID: "model-e", Reasoning: provider.Reasoning{Known: true, Takes: true, Default: "low"}}
	if got := provider.ResponsesReasoning(lead, provider.Ask{Set: true}); !reflect.DeepEqual(got, map[string]any{"effort": "low"}) {
		t.Fatalf("reasoning asked with no effort sends %v rather than the provider's default", got)
	}
}

// What the provider's refusals taught changes every wire the same way
func TestReasoningFromRefusals(t *testing.T) {
	learned := func(field, remedy string) provider.Facts {
		return provider.Facts{ID: "model-a", Refused: map[string]string{field: remedy}}
	}
	if got := provider.ChatReasoning(learned(provider.FieldReasoningEffort, provider.OneOf("low", "high")), provider.Ask{Set: true, Effort: "medium"}); !reflect.DeepEqual(got, map[string]any{"reasoning_effort": "low"}) {
		t.Fatalf("medium where the refusal named low and high sends %v", got)
	}
	if got := provider.ChatReasoning(learned(provider.FieldReasoningEffort, provider.RemedyDrop), askHigh); got != nil {
		t.Fatalf("a refused field is sent: %v", got)
	}
	if got := provider.AnthropicThinking(learned(provider.FieldThinking, provider.RemedyOn), askOff, 0); len(got) != 0 {
		t.Fatalf("an off form the provider refused is sent: %v", got)
	}
	if got := provider.AnthropicThinking(learned("thinking.type", provider.UseValue("between_tools")), askOff, 0); !reflect.DeepEqual(got,
		map[string]any{"thinking": map[string]any{"type": "between_tools"}}) {
		t.Fatalf("the off form the refusal named is not sent: %v", got)
	}
	budgeted := learned(provider.FieldOutputEffort, provider.RemedyDrop)
	if got := provider.AnthropicThinking(budgeted, askHigh, 0); got["thinking"].(map[string]any)["budget_tokens"] != 16000 {
		t.Fatalf("a refused effort does not fall back on a budget: %v", got)
	}
}

// The temperature a request is sent with: the kind's rule, then what a source states, then what a refusal taught, then the one asked
func TestTemperatureFromFacts(t *testing.T) {
	wanted, fixed := 0.7, 0.3
	cases := []struct {
		name  string
		spec  provider.Spec
		facts provider.Facts
		want  *float64
	}{
		{"an unknown model", provider.Spec{}, provider.Facts{ID: "model-a"}, &wanted},
		{"a kind that sends none", provider.Spec{OmitTemperature: true}, provider.Facts{ID: "model-a"}, nil},
		{"a kind's fixed one", provider.Spec{FixedTemperature: &fixed}, provider.Facts{ID: "model-a"}, &fixed},
		{"a model a source says takes none", provider.Spec{}, provider.Facts{ID: "model-a", Temperature: provider.No}, nil},
		{"a refused temperature", provider.Spec{}, provider.Facts{ID: "model-a", Refused: map[string]string{"temperature": provider.RemedyDrop}}, nil},
		{"the one value a refusal named", provider.Spec{}, provider.Facts{ID: "model-a",
			Refused: map[string]string{"temperature": provider.UseValue(1)}}, new(1.0)},
		{"the nearest value a refusal listed", provider.Spec{}, provider.Facts{ID: "model-a",
			Refused: map[string]string{"temperature": provider.OneOf("0", "1")}}, new(1.0)},
	}
	for _, c := range cases {
		got := c.spec.Temperature(c.facts, &wanted)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
