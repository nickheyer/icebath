package models

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func TestTheControlPlaneFillsTheListing(t *testing.T) {
	rows := models.Rows([]any{map[string]any{"id": "accounts/vendor/models/model-a", "supports_chat": true, "supports_tools": true,
		"context_length": float64(131072)}}, Read)
	control := Control([]any{
		map[string]any{"name": "accounts/vendor/models/model-a", "displayName": "Model A", "contextLength": float64(65536),
			"supportsImageInput": true, "huggingFaceUrl": "https://huggingface.co/vendor/model-a", "deprecationDate": map[string]any{
				"year": float64(2020), "month": float64(1), "day": float64(1)}},
		map[string]any{"displayName": "no name"},
	})
	if len(control) != 1 {
		t.Fatalf("Control returned %+v; want 1 row", control)
	}
	rows[0].Fill(control[0])
	a := rows[0]
	if a.Kind != "chat" || a.Tools != provider.Yes || a.Window != 131072 || a.Title != "Model A" || !a.Takes("image") ||
		a.Repo != "vendor/model-a" || !a.Deprecated {
		t.Errorf("unexpected merged row: %+v", a)
	}
}
