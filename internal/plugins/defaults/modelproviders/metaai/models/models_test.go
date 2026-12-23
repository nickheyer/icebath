package models

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
)

// Read sets Trains only when a boolean input-training field says so.
func TestReadMarksTraining(t *testing.T) {
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(`{"data": [
		{"id": "model-a", "object": "model", "data_policy": {"trains_on_inputs": true}},
		{"id": "model-b", "object": "model", "may_train_on_prompts": false},
		{"id": "model-c", "object": "model", "capabilities": {"trained_for_tool_use": true}},
		{"id": "model-d", "object": "model", "trains_on_user_data": "sometimes"}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Data, Read)
	if len(rows) != 4 {
		t.Fatalf("rows = %+v", rows)
	}
	if !rows[0].Trains {
		t.Fatalf("model-a = %+v", rows[0])
	}
	for _, row := range rows[1:] {
		if row.Trains {
			t.Fatalf("%s = %+v", row.ID, row)
		}
	}
}
