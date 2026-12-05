package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Ollama's tags listing gives each model's abilities and details, and hides a model that neither completes nor embeds.
func TestTagReadsDetails(t *testing.T) {
	var reply struct {
		Models []any `json:"models"`
	}
	if err := json.Unmarshal([]byte(`{"models": [
		{"name": "model-a:large", "model": "model-a:large", "modified_at": "2026-06-04T00:00:00Z", "size": 168268709272, "digest": "abc123",
		 "details": {"parent_model": "", "format": "gguf", "family": "family-a", "families": ["family-a"], "parameter_size": "120B",
		  "quantization_level": "MXFP4"},
		 "capabilities": ["completion", "tools", "thinking", "vision"]},
		{"name": "model-b", "model": "model-b", "details": {"family": ""}, "capabilities": ["decision"]}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Models, Tag)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.ID != "model-a:large" || a.Kind != "chat" || a.Hidden || a.Tools != provider.Yes || !a.Reasoning.Takes || !a.Takes("image") {
		t.Fatalf("model-a = %+v", a)
	}
	if a.Extra[ExtraFamily] != "family-a" || a.Extra[ExtraParameters] != "120B" || a.Extra[ExtraQuantization] != "MXFP4" ||
		a.Extra[ExtraSize] != int64(168268709272) || !slices.Equal(a.Extra[ExtraFamilies].([]string), []string{"family-a"}) {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	if _, stated := a.Extra[ExtraParent]; stated {
		t.Fatalf("model-a parent = %v", a.Extra[ExtraParent])
	}
	if b := rows[1]; !b.Hidden {
		t.Fatalf("model-b = %+v", b)
	}
}
