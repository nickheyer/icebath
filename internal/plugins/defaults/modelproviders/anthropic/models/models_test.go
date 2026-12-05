package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

func TestTheModelsAPIStatesEveryFactItCarries(t *testing.T) {
	var page map[string]any
	if err := json.Unmarshal([]byte(`{"data": [
		{"type": "model", "id": "model-a", "display_name": "Model A", "created_at": "2026-01-02T00:00:00Z", "max_input_tokens": 400000,
		 "max_tokens": 64000, "capabilities": {"image_input": {"supported": true}, "pdf_input": {"supported": false},
		 "structured_outputs": {"supported": true}, "thinking": {"supported": true, "types": {"enabled": {"supported": false},
		 "adaptive": {"supported": true}, "disabled": {"supported": false}}}, "effort": {"supported": true, "low": {"supported": true},
		 "high": {"supported": true}, "max": {"supported": true}, "xhigh": {"supported": false}}}},
		{"type": "model", "id": "model-b", "capabilities": "unknown"},
		{"type": "model"}
	], "has_more": false}`), &page); err != nil {
		t.Fatal(err)
	}
	rows := Read(page["data"].([]any))
	if len(rows) != 2 {
		t.Fatalf("the rows are %+v", rows)
	}
	a := rows[0]
	if a.ID != "model-a" || a.Title != "Model A" || a.Kind != "chat" || a.Window != 400000 || a.MaxInput != 400000 || a.MaxOutput != 64000 {
		t.Errorf("the first row is %+v", a)
	}
	if !a.Takes("image") || a.Takes("pdf") || a.Structured != provider.Yes || a.Released.Year() != 2026 {
		t.Errorf("the first row's abilities are %+v", a)
	}
	if r := a.Reasoning; !r.Known || !r.Takes || r.Budget || !r.Mandatory || r.Toggle || !slices.Equal(r.Efforts, []string{"low", "high", "max"}) {
		t.Errorf("the first row's reasoning is %+v", r)
	}
	if b := rows[1]; b.ID != "model-b" || b.Reasoning.Known || len(b.Inputs) != 0 {
		t.Errorf("a row whose capabilities have an unknown shape states %+v", b)
	}
}

func TestPagesFollowTheCursorOnce(t *testing.T) {
	seen := map[string]bool{}
	if got := next(map[string]any{"has_more": true, "last_id": "model-a"}, seen); got != "model-a" {
		t.Errorf("the next page starts after %q", got)
	}
	if got := next(map[string]any{"has_more": true, "last_id": "model-a"}, seen); got != "" {
		t.Errorf("a cursor seen before gave %q", got)
	}
	if got := target("https://example.test/v1", "model-b"); got != "https://example.test/v1/models?after_id=model-b&limit=1000" {
		t.Errorf("the address is %q", got)
	}
}
