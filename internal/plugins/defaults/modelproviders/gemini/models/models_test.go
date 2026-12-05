package models

import (
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// decoded returns a JSON fixture as the HTTP helper decodes it.
func decoded(t *testing.T, raw string) any {
	t.Helper()
	var data any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// A page of Google's native listing gives every fact of each model, its kind from its methods, and the next page's token.
func TestPageReadsNativeListing(t *testing.T) {
	rows, next, ok := Page(decoded(t, `{"models": [
		{"name": "models/model-a", "baseModelId": "model-base", "version": "001", "displayName": "Model A", "inputTokenLimit": 1048576,
		 "outputTokenLimit": 65536, "supportedGenerationMethods": ["generateContent", "countTokens", "createCachedContent"],
		 "temperature": 1, "maxTemperature": 2, "topP": 0.95, "topK": 64, "thinking": true},
		{"name": "models/model-b", "supportedGenerationMethods": ["embedContent"]},
		{"name": "models/model-c", "supportedGenerationMethods": ["bidiGenerateContent"]},
		{"displayName": "no name"}
	], "nextPageToken": "page-2"}`))
	if !ok || next != "page-2" || len(rows) != 3 {
		t.Fatalf("Page = %d rows, next %q, ok %v", len(rows), next, ok)
	}
	a := rows[0]
	if a.ID != "model-a" || a.Title != "Model A" || a.Canonical != "model-base" || a.Window != 1048576 || a.MaxInput != 1048576 ||
		a.MaxOutput != 65536 || a.Kind != "chat" || a.Caching != provider.Yes || a.Temperature != provider.Yes {
		t.Fatalf("model-a = %+v", a)
	}
	if !a.Reasoning.Known || !a.Reasoning.Takes {
		t.Fatalf("model-a reasoning = %+v", a.Reasoning)
	}
	if a.Extra[ExtraMaxTemperature] != 2.0 || a.Extra[ExtraTopK] != 64.0 || a.Extra[ExtraVersion] != "001" {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	if b := rows[1]; b.Kind != "embedding" || b.Caching != provider.No || b.Hidden {
		t.Fatalf("model-b = %+v", b)
	}
	if c := rows[2]; !c.Hidden || c.Kind != "" {
		t.Fatalf("model-c = %+v", c)
	}
}

// The last page has no next token, an OpenAI compatible reply is read as such a listing, and any other reply gives nothing.
func TestPageShapes(t *testing.T) {
	if _, next, ok := Page(decoded(t, `{"models": [{"name": "models/model-a"}]}`)); !ok || next != "" {
		t.Fatalf("last page: next %q, ok %v", next, ok)
	}
	rows, next, ok := Page(decoded(t, `{"data": [{"id": "model-d", "object": "model"}]}`))
	if !ok || next != "" || len(rows) != 1 || rows[0].ID != "model-d" {
		t.Fatalf("data reply = %+v, %q, %v", rows, next, ok)
	}
	if rows, _, ok := Page(decoded(t, `{"error": {"code": 403}}`)); ok || rows != nil {
		t.Fatalf("error reply = %+v, %v", rows, ok)
	}
}
