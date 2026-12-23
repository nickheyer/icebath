package models

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
)

func TestBothListingsMergeByID(t *testing.T) {
	rows := models.Rows([]any{
		map[string]any{"id": "vendor/model-a", "metadata": map[string]any{"display_name": "Model A", "context_length": float64(128000),
			"max_tokens": float64(4096), "tags": []any{"chat", "vision"}, "pricing": map[string]any{"input_tokens": float64(0.5),
				"output_tokens": float64(1)}}},
		map[string]any{"id": "vendor/model-b", "metadata": "unknown"},
	}, Read)
	own := Native([]any{
		map[string]any{"model_name": "vendor/model-a", "type": "text-generation", "deprecated": float64(1700000000)},
		map[string]any{"model_name": "vendor/model-c", "type": "text-to-image"},
	})
	merged := Merge(rows, own)
	if len(merged) != 3 {
		t.Fatalf("Merge returned %+v; want 3 rows", merged)
	}
	a := merged[0]
	if a.Title != "Model A" || a.Kind != "chat" || a.Window != 128000 || a.MaxOutput != 4096 || !a.Takes("image") || !a.Deprecated ||
		a.Price == nil || a.Price.Input != "0.5" {
		t.Errorf("unexpected merged model-a row: %+v", a)
	}
	if b := merged[1]; b.ID != "vendor/model-b" || b.Kind != "" || b.Window != 0 {
		t.Errorf("expected unknown metadata to be ignored, got %+v", b)
	}
	if c := merged[2]; c.ID != "vendor/model-c" || c.Kind != "image" {
		t.Errorf("unexpected native-only row: %+v", c)
	}
}
