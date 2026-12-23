package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// listing is a synthetic OpenRouter model listing response for tests.
const listing = `{"data": [
  {"id": "vendor/model-a", "canonical_slug": "vendor/model-a-20990101", "hugging_face_id": "vendor/model-a-weights", "name": "Vendor: Model A",
   "created": 4070908800, "description": "A model.", "context_length": 200000,
   "architecture": {"modality": "text+image->text", "input_modalities": ["text", "image"], "output_modalities": ["text"], "tokenizer": "Other",
    "instruct_type": null},
   "pricing": {"prompt": "0.000001", "completion": "0.000004", "input_cache_read": "0.0000001", "request": "0", "image": "0.002"},
   "top_provider": {"context_length": 200000, "max_completion_tokens": 64000, "is_moderated": false},
   "per_request_limits": null, "supported_parameters": ["tools", "tool_choice", "reasoning", "temperature", "response_format"],
   "reasoning": {"supported_efforts": ["low", "high"], "mandatory": true}, "default_parameters": {"temperature": 0.7}},
  {"id": "vendor/model-b:free", "name": "Vendor: Model B (free)", "context_length": 32768,
   "architecture": {"input_modalities": ["text"], "output_modalities": ["text"]},
   "pricing": {"prompt": "0", "completion": "0"}, "supported_parameters": ["temperature"], "expiration_date": "2099-01-01"},
  {"id": "router/model-c", "name": "Router: Model C", "pricing": {"prompt": "-1", "completion": "-1"},
   "top_provider": {"context_length": 2000000}}
]}`

func rows(t *testing.T) []provider.Facts {
	t.Helper()
	var reply map[string]any
	if err := json.Unmarshal([]byte(listing), &reply); err != nil {
		t.Fatal(err)
	}
	items, _ := reply["data"].([]any)
	return models.Rows(items, Read)
}

func TestRead(t *testing.T) {
	listed := rows(t)
	if len(listed) != 3 {
		t.Fatalf("listing returned %d rows, want 3", len(listed))
	}
	a := listed[0]
	if a.Title != "Vendor: Model A" || a.Canonical != "vendor/model-a-20990101" || a.Repo != "vendor/model-a-weights" {
		t.Fatalf("model-a names are wrong: %+v", a)
	}
	if a.Window != 200000 || a.MaxOutput != 64000 || !a.Takes("image") || a.Released.IsZero() {
		t.Fatalf("model-a sizes are wrong: %+v", a)
	}
	if a.Tools != provider.Yes || a.Temperature != provider.Yes || a.Structured != provider.Yes {
		t.Fatalf("model-a abilities are wrong: %+v", a)
	}
	if !a.Reasoning.Takes || !a.Reasoning.Mandatory || !slices.Equal(a.Reasoning.Efforts, []string{"low", "high"}) {
		t.Fatalf("model-a reasoning is wrong: %+v", a.Reasoning)
	}
	if a.Price == nil || a.Price.Input != "1" || a.Price.Output != "4" || a.Price.CacheRead != "0.1" {
		t.Fatalf("model-a price is wrong: %+v", a.Price)
	}
	for _, key := range []string{ExtraDescription, ExtraTokenizer, ExtraModerated, ExtraDefaults, ExtraParameters, ExtraPricing} {
		if _, ok := a.Extra[key]; !ok {
			t.Fatalf("model-a missing %s in Extra: %v", key, a.Extra)
		}
	}
	if _, ok := a.Extra[ExtraInstructType]; ok {
		t.Fatal("null instruct_type should not be stored in Extra")
	}
	b := listed[1]
	if !models.Free(b.Price) || !b.Deprecated || b.Tools != provider.No {
		t.Fatalf("model-b facts are wrong: %+v", b)
	}
	c := listed[2]
	if c.Price != nil || c.Extra[ExtraPriceVaries] != true || c.Window != 2000000 {
		t.Fatalf("model-c facts are wrong: %+v", c)
	}
}
