package provider_test

import (
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

var (
	askHigh = provider.Ask{Set: true, Effort: "high"}
	askOff  = provider.Ask{Set: true, Off: true}
)

// TestReasoningOfAnUnknownModel checks default wire formatting when model reasoning metadata is absent.
func TestReasoningOfAnUnknownModel(t *testing.T) {
	unknown := provider.Facts{ID: "model-a"}
	if got := provider.ChatReasoning(unknown, provider.Ask{}); got != nil {
		t.Fatalf("unset ask sent %v", got)
	}
	if got := provider.AnthropicThinking(unknown, provider.Ask{}, 1000); len(got) != 0 {
		t.Fatalf("unset Anthropic ask sent %v", got)
	}
	cases := []struct {
		name string
		got  map[string]any
		want map[string]any
	}{
		{"chat effort", provider.ChatReasoning(unknown, askHigh), map[string]any{"reasoning_effort": "high"}},
		{"chat off", provider.ChatReasoning(unknown, askOff), map[string]any{"reasoning_effort": "none"}},
		{"Responses effort", provider.ResponsesReasoning(unknown, askHigh), map[string]any{"effort": "high"}},
		{"Responses off", provider.ResponsesReasoning(unknown, askOff), map[string]any{"effort": "none"}},
		{"router object", provider.NestedReasoning(unknown, askHigh), map[string]any{"reasoning": map[string]any{"enabled": true, "effort": "high"}}},
		{"Anthropic effort", provider.AnthropicThinking(unknown, askHigh, 1000),
			map[string]any{"thinking": map[string]any{"type": "adaptive", "display": "summarized"}, "output_config": map[string]any{"effort": "high"}}},
		{"Anthropic off", provider.AnthropicThinking(unknown, askOff, 1000), map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"Anthropic mapped effort", provider.AnthropicThinking(unknown, provider.Ask{Set: true, Effort: "ultra"}, 1000),
			map[string]any{"thinking": map[string]any{"type": "adaptive", "display": "summarized"}, "output_config": map[string]any{"effort": "max"}}},
		{"Gemini effort", provider.GeminiThinking(unknown, askHigh), map[string]any{"includeThoughts": true, "thinkingLevel": "high"}},
		{"Gemini off", provider.GeminiThinking(unknown, askOff), map[string]any{"includeThoughts": false, "thinkingBudget": 0}},
	}
	for _, c := range cases {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
	extra, top := provider.ThinkingToggle(unknown, askHigh, true)
	if !reflect.DeepEqual(extra, map[string]any{"thinking": map[string]any{"type": "enabled"}}) ||
		!reflect.DeepEqual(top, map[string]any{"reasoning_effort": "high"}) {
		t.Fatalf("toggled effort sent %v and %v", extra, top)
	}
}

// TestReasoningFromFacts checks reasoning payload resolution from known model capabilities.
func TestReasoningFromFacts(t *testing.T) {
	none := provider.Facts{ID: "model-a", Reasoning: provider.Reasoning{Known: true}}
	if provider.ChatReasoning(none, askHigh) != nil || provider.GeminiThinking(none, askHigh) != nil || len(provider.AnthropicThinking(none, askHigh, 0)) != 0 {
		t.Fatal("non-reasoning model sent reasoning fields")
	}
	levels := provider.Facts{ID: "model-b", Reasoning: provider.Reasoning{Known: true, Takes: true, Efforts: []string{"low", "medium", "high"}}}
	if got := provider.ChatReasoning(levels, provider.Ask{Set: true, Effort: "xhigh"}); !reflect.DeepEqual(got, map[string]any{"reasoning_effort": "high"}) {
		t.Fatalf("xhigh clamped to %v, want high", got)
	}
	if got := provider.ChatReasoning(levels, askOff); got != nil {
		t.Fatalf("model without off switch sent %v", got)
	}
	toggled := levels
	toggled.Reasoning.Toggle = true
	if got := provider.AnthropicThinking(toggled, askOff, 0); !reflect.DeepEqual(got, map[string]any{"thinking": map[string]any{"type": "disabled"}}) {
		t.Fatalf("toggled model disable sent %v", got)
	}
	mandatory := provider.Facts{ID: "model-c", Reasoning: provider.Reasoning{Known: true, Takes: true, Mandatory: true}}
	if got := provider.AnthropicThinking(mandatory, askOff, 0); len(got) != 0 {
		t.Fatalf("mandatory reasoning model disable sent %v", got)
	}
	budget := provider.Facts{ID: "model-d", Reasoning: provider.Reasoning{Known: true, Takes: true, Budget: true, Toggle: true}}
	want := map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 16000}, "temperature": 1, "max_tokens": 16000 + 4096}
	if got := provider.AnthropicThinking(budget, askHigh, 1000); !reflect.DeepEqual(got, want) {
		t.Fatalf("budget model high = %v, want %v", got, want)
	}
	if got := provider.GeminiThinking(budget, askHigh); !reflect.DeepEqual(got, map[string]any{"includeThoughts": true, "thinkingBudget": 16000}) {
		t.Fatalf("Gemini budget model high = %v", got)
	}
	if got := provider.GeminiThinking(budget, askOff); !reflect.DeepEqual(got, map[string]any{"includeThoughts": false, "thinkingBudget": 0}) {
		t.Fatalf("Gemini budget model off = %v", got)
	}
	lead := provider.Facts{ID: "model-e", Reasoning: provider.Reasoning{Known: true, Takes: true, Default: "low"}}
	if got := provider.ResponsesReasoning(lead, provider.Ask{Set: true}); !reflect.DeepEqual(got, map[string]any{"effort": "low"}) {
		t.Fatalf("empty effort ask = %v, want default low", got)
	}
}

// TestReasoningFromRefusals checks that learned field refusals apply consistently across wire formats.
func TestReasoningFromRefusals(t *testing.T) {
	learned := func(field, remedy string) provider.Facts {
		return provider.Facts{ID: "model-a", Refused: map[string]string{field: remedy}}
	}
	if got := provider.ChatReasoning(learned(provider.FieldReasoningEffort, provider.OneOf("low", "high")), provider.Ask{Set: true, Effort: "medium"}); !reflect.DeepEqual(got, map[string]any{"reasoning_effort": "low"}) {
		t.Fatalf("clamped OneOf effort = %v, want low", got)
	}
	if got := provider.ChatReasoning(learned(provider.FieldReasoningEffort, provider.RemedyDrop), askHigh); got != nil {
		t.Fatalf("dropped field still sent: %v", got)
	}
	if got := provider.AnthropicThinking(learned(provider.FieldThinking, provider.RemedyOn), askOff, 0); len(got) != 0 {
		t.Fatalf("RemedyOn still sent disabled form: %v", got)
	}
	if got := provider.AnthropicThinking(learned("thinking.type", provider.UseValue("between_tools")), askOff, 0); !reflect.DeepEqual(got,
		map[string]any{"thinking": map[string]any{"type": "between_tools"}}) {
		t.Fatalf("UseValue override = %v", got)
	}
	budgeted := learned(provider.FieldOutputEffort, provider.RemedyDrop)
	if got := provider.AnthropicThinking(budgeted, askHigh, 0); got["thinking"].(map[string]any)["budget_tokens"] != 16000 {
		t.Fatalf("dropped effort did not fall back to token budget: %v", got)
	}
}

// TestTemperatureFromFacts checks temperature resolution across spec rules, model facts, refusals, and requested values.
func TestTemperatureFromFacts(t *testing.T) {
	wanted, fixed := 0.7, 0.3
	cases := []struct {
		name  string
		spec  provider.Spec
		facts provider.Facts
		want  *float64
	}{
		{"unknown model", provider.Spec{}, provider.Facts{ID: "model-a"}, &wanted},
		{"omitted by spec", provider.Spec{OmitTemperature: true}, provider.Facts{ID: "model-a"}, nil},
		{"fixed by spec", provider.Spec{FixedTemperature: &fixed}, provider.Facts{ID: "model-a"}, &fixed},
		{"unsupported by model", provider.Spec{}, provider.Facts{ID: "model-a", Temperature: provider.No}, nil},
		{"dropped by refusal", provider.Spec{}, provider.Facts{ID: "model-a", Refused: map[string]string{"temperature": provider.RemedyDrop}}, nil},
		{"fixed value from refusal", provider.Spec{}, provider.Facts{ID: "model-a",
			Refused: map[string]string{"temperature": provider.UseValue(1)}}, new(1.0)},
		{"nearest allowed value from refusal", provider.Spec{}, provider.Facts{ID: "model-a",
			Refused: map[string]string{"temperature": provider.OneOf("0", "1")}}, new(1.0)},
	}
	for _, c := range cases {
		got := c.spec.Temperature(c.facts, &wanted)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
