package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

func decoded(t *testing.T, raw string) any {
	t.Helper()
	var data any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// fixture is a Copilot models reply with a chat model served on both chat APIs, a model served on the Responses API alone, a model
// hidden from the picker, a code completion model and an embedding model.
const fixture = `{"object": "list", "data": [
	{"id": "model-a", "name": "Model A", "vendor": "Vendor One", "version": "model-a-001", "preview": false, "is_chat_default": true,
	 "is_chat_fallback": true, "model_picker_enabled": true, "model_picker_category": "versatile",
	 "billing": {"is_premium": false, "multiplier": 0}, "policy": {"state": "enabled", "terms": "Terms A"},
	 "supported_endpoints": ["/chat/completions", "/responses"],
	 "capabilities": {"type": "chat", "family": "family-a", "tokenizer": "o200k_base",
	  "limits": {"max_context_window_tokens": 200000, "max_prompt_tokens": 128000, "max_output_tokens": 16384,
	   "vision": {"max_prompt_images": 5, "max_prompt_image_size": 3145728, "supported_media_types": ["image/png"]}},
	  "supports": {"tool_calls": true, "parallel_tool_calls": true, "streaming": true, "structured_outputs": true, "vision": true,
	   "reasoning_effort": ["low", "medium", "high"]}}},
	{"id": "model-b", "name": "Model B", "preview": true, "model_picker_enabled": true, "billing": {"is_premium": true, "multiplier": 3},
	 "supported_endpoints": ["/responses"],
	 "capabilities": {"type": "chat", "limits": {"max_prompt_tokens": 64000},
	  "supports": {"tool_calls": true, "adaptive_thinking": true, "max_thinking_budget": 32000, "min_thinking_budget": 1024}}},
	{"id": "model-c", "model_picker_enabled": false, "capabilities": {"type": "chat", "supports": {"tool_calls": false}}},
	{"id": "model-d", "supported_endpoints": ["/completions"], "capabilities": {"type": "chat"}},
	{"id": "model-e", "capabilities": {"type": "embeddings"}},
	{"id": "model-a"}
]}`

// A Copilot models reply gives each model once, with every fact it states, and the APIs it is served on from its endpoints.
func TestRowsReadCopilotReply(t *testing.T) {
	rows, ok := Rows(decoded(t, fixture))
	if !ok || len(rows) != 5 {
		t.Fatalf("Rows = %d rows, ok %v", len(rows), ok)
	}
	a := rows[0]
	if a.ID != "model-a" || a.Title != "Model A" || a.Vendor != "Vendor One" || !a.Default || a.Kind != "chat" || a.Window != 200000 ||
		a.MaxInput != 128000 || a.MaxOutput != 16384 || a.Usable != 0.64 || a.Tools != provider.Yes || a.Structured != provider.Yes ||
		!a.Takes("image") || a.Hidden {
		t.Fatalf("model-a = %+v", a)
	}
	if !slices.Equal(a.APIs, []provider.APIMode{provider.ModeChatCompletions, provider.ModeCodexResponses}) {
		t.Fatalf("model-a APIs = %v", a.APIs)
	}
	if !a.Reasoning.Known || !a.Reasoning.Takes || !slices.Equal(a.Reasoning.Efforts, []string{"low", "medium", "high"}) {
		t.Fatalf("model-a reasoning = %+v", a.Reasoning)
	}
	if a.Extra[ExtraTokenizer] != "o200k_base" || a.Extra[ExtraFamily] != "family-a" || a.Extra[ExtraPolicy] != "enabled" ||
		a.Extra[ExtraImages] != 5 || a.Extra[ExtraFallback] != true {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	b := rows[1]
	if !slices.Equal(b.APIs, []provider.APIMode{provider.ModeCodexResponses}) || b.Window != 64000 || b.Usable != 0 {
		t.Fatalf("model-b = %+v", b)
	}
	if !b.Reasoning.Takes || !b.Reasoning.Budget || len(b.Reasoning.Efforts) != 0 || b.Extra[ExtraMultiplier] != 3.0 ||
		b.Extra[ExtraPreview] != true || b.Extra[ExtraThinkingBudget] != 32000 {
		t.Fatalf("model-b = %+v", b)
	}
	if c := rows[2]; !c.Hidden || c.Tools != provider.No || !c.Reasoning.Known || c.Reasoning.Takes {
		t.Fatalf("model-c = %+v", c)
	}
	if d := rows[3]; d.Kind != "completion" || d.Chat() {
		t.Fatalf("model-d = %+v", d)
	}
	if e := rows[4]; e.Kind != "embedding" || e.Chat() {
		t.Fatalf("model-e = %+v", e)
	}
}

// A reply that enables no chat model in the picker does not use the flag, so no model is hidden by it.
func TestRowsIgnoreUnusedPickerFlag(t *testing.T) {
	rows, ok := Rows(decoded(t, `[{"id": "model-a", "model_picker_enabled": false}, {"id": "model-b", "model_picker_enabled": false}]`))
	if !ok || len(rows) != 2 || rows[0].Hidden || rows[1].Hidden {
		t.Fatalf("Rows = %+v, %v", rows, ok)
	}
	if _, ok := Rows(decoded(t, `{"error": "unauthorized"}`)); ok {
		t.Fatal("a reply with no list was read")
	}
}
