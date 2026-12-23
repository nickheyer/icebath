package models

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func TestTheGatewaysTagsStateAbilities(t *testing.T) {
	rows := models.Rows([]any{
		map[string]any{"id": "vendor/model-a", "name": "Model A", "type": "language", "context_window": float64(200000), "max_tokens": float64(8000),
			"tags": []any{"tool-use", "reasoning", "vision", "implicit-caching"}, "released": float64(1767225600),
			"pricing": map[string]any{"input": "0.000001", "output": "0.000002"}},
		map[string]any{"id": "vendor/model-b", "type": "embedding", "tags": []any{}},
		map[string]any{"id": "vendor/model-c", "tags": "unknown"},
	}, read)
	if len(rows) != 3 {
		t.Fatalf("got %d rows (%+v), want 3", len(rows), rows)
	}
	a := rows[0]
	if a.Kind != "chat" || a.Window != 200000 || a.MaxOutput != 8000 || a.Tools != provider.Yes || !a.Reasoning.Takes || !a.Takes("image") ||
		a.Caching != provider.Yes || a.Released.IsZero() || a.Price == nil || a.Price.Input != "1" {
		t.Errorf("first row = %+v", a)
	}
	if b := rows[1]; b.Kind != "embedding" || b.Tools != provider.No || b.Reasoning.Takes {
		t.Errorf("second row = %+v", b)
	}
	if c := rows[2]; c.Tools != provider.Unknown || c.Reasoning.Known {
		t.Errorf("non-array tags produced unexpected capabilities: %+v", c)
	}
}
