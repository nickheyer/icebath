package models

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Read extracts NVIDIA model metadata when present and leaves minimal entries unset.
func TestReadNvidiaListing(t *testing.T) {
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(`{"object": "list", "data": [
		{"id": "vendor/model-a", "object": "model", "owned_by": "vendor", "context_window": 1048576, "model_type": "vlm",
		 "supports_structured_output": true, "supports_thinking": true, "supports_tools": true},
		{"id": "vendor/model-b", "object": "model", "owned_by": "vendor"}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Data, Read)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.Vendor != "vendor" || a.Window != 1048576 || a.Kind != "chat" || !a.Takes("image") || a.Tools != provider.Yes ||
		a.Structured != provider.Yes || !a.Reasoning.Known || !a.Reasoning.Takes {
		t.Fatalf("model-a = %+v", a)
	}
	if b := rows[1]; b.Kind != "" || b.Tools != provider.Unknown || b.Reasoning.Known || len(b.Inputs) != 0 {
		t.Fatalf("model-b = %+v", b)
	}
}
