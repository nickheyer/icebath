package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// LM Studio's listing gives the loaded window and the largest one, abilities, details and reasoning options of each model.
func TestReadLMStudioListing(t *testing.T) {
	var reply struct {
		Models []any `json:"models"`
	}
	if err := json.Unmarshal([]byte(`{"models": [
		{"type": "vlm", "publisher": "vendor", "key": "vendor/model-a", "display_name": "Model A", "architecture": "arch-a",
		 "quantization": {"name": "Q4_K_M", "bits_per_weight": 4}, "size_bytes": 5000000000, "params_string": "8B", "format": "gguf",
		 "max_context_length": 131072, "loaded_instances": [{"id": "vendor/model-a", "config": {"context_length": 8192}}],
		 "capabilities": {"vision": true, "trained_for_tool_use": true, "reasoning": {"allowed_options": ["off", "on"], "default": "on"}}},
		{"type": "llm", "key": "vendor/model-b", "max_context_length": 32768, "loaded_instances": [],
		 "capabilities": {"trained_for_tool_use": false, "reasoning": {"allowed_options": ["low", "medium", "high"], "default": "medium"}}},
		{"type": "embedding", "key": "vendor/model-c", "max_context_length": 2048}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Models, Read)
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.ID != "vendor/model-a" || a.Title != "Model A" || a.Vendor != "vendor" || a.Window != 8192 || a.Largest != 131072 ||
		!a.Takes("image") || a.Tools != provider.Yes || a.Kind != "chat" {
		t.Fatalf("model-a = %+v", a)
	}
	if r := a.Reasoning; !r.Known || !r.Takes || !r.Toggle || r.Mandatory || len(r.Efforts) != 0 {
		t.Fatalf("model-a reasoning = %+v", r)
	}
	if a.Extra[ExtraQuantization] != "Q4_K_M" || a.Extra[ExtraLoaded] != true || a.Extra[ExtraParameters] != "8B" {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	b := rows[1]
	if b.Window != 32768 || b.Largest != 0 || b.Tools != provider.No || b.Extra[ExtraLoaded] != false {
		t.Fatalf("model-b = %+v", b)
	}
	if r := b.Reasoning; !r.Takes || r.Toggle || !r.Mandatory || !slices.Equal(r.Efforts, []string{"low", "medium", "high"}) ||
		r.Default != "medium" {
		t.Fatalf("model-b reasoning = %+v", r)
	}
	if c := rows[2]; c.Kind != "embedding" || c.Chat() {
		t.Fatalf("model-c = %+v", c)
	}
}
