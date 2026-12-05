package models

import (
	"encoding/json"
	"testing"
)

func decoded(t *testing.T, raw string) any {
	t.Helper()
	var data any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// An Anthropic style page gives its models and the id to read the next page after while it has more; an OpenAI style reply has one page.
func TestPage(t *testing.T) {
	rows, after, ok := Page(decoded(t, `{"data": [{"type": "model", "id": "model-a", "display_name": "Model A", "created_at": "2026-01-01T00:00:00Z"},
		{"type": "model", "id": "model-b"}], "has_more": true, "first_id": "model-a", "last_id": "model-b"}`))
	if !ok || after != "model-b" || len(rows) != 2 || rows[0].Title != "Model A" || rows[0].Released.IsZero() {
		t.Fatalf("Page = %+v, %q, %v", rows, after, ok)
	}
	if _, after, ok := Page(decoded(t, `{"object": "list", "data": [{"id": "model-c", "object": "model"}]}`)); !ok || after != "" {
		t.Fatalf("last page: %q, %v", after, ok)
	}
	if _, _, ok := Page(decoded(t, `{"type": "error", "error": {"type": "authentication_error"}}`)); ok {
		t.Fatal("an error reply was read")
	}
}
