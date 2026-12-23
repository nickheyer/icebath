package models

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func rows(t *testing.T, raw, key string, read func(map[string]any, *provider.Facts)) []provider.Facts {
	t.Helper()
	var reply map[string]any
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	items, _ := reply[key].([]any)
	return models.Rows(items, read)
}

func TestMerge(t *testing.T) {
	listed := rows(t, `{"data": [{"id": "model-a", "object": "model", "created": 4070908800, "owned_by": "vendor-a"},
		{"id": "model-b-latest", "object": "model", "owned_by": "vendor-a"}]}`, "data", nil)
	language := rows(t, `{"models": [
		{"id": "model-a", "input_modalities": ["text", "image"], "output_modalities": ["text"], "prompt_text_token_price": 20000,
		 "cached_prompt_text_token_price": 5000, "completion_text_token_price": 100000, "prompt_image_token_price": 20000, "version": "1.0",
		 "aliases": ["model-a-latest"]},
		{"id": "model-b", "aliases": ["model-b-latest"], "prompt_text_token_price": 0, "completion_text_token_price": 0},
		{"id": "model-c", "prompt_text_token_price": "free"}]}`, "models", ReadLanguage)
	merged := Merge(listed, language)
	if len(merged) != 3 {
		t.Fatalf("got %d merged rows, want 3", len(merged))
	}
	a := merged[0]
	if a.ID != "model-a" || a.Vendor != "vendor-a" || a.Released.IsZero() || !a.Takes("image") || a.Kind != "chat" {
		t.Fatalf("model-a facts are wrong: %+v", a)
	}
	if a.Price == nil || a.Price.Input != "2" || a.Price.Output != "10" || a.Price.CacheRead != "0.5" || a.Extra[ExtraVersion] != "1.0" {
		t.Fatalf("model-a price is wrong: %+v", a.Price)
	}
	b := merged[1]
	if b.ID != "model-b-latest" || !models.Free(b.Price) {
		t.Fatalf("model-b is not matched by its alias: %+v", b)
	}
	if c := merged[2]; c.ID != "model-c" || c.Price != nil {
		t.Fatalf("model-c facts are wrong: %+v", c)
	}
}
