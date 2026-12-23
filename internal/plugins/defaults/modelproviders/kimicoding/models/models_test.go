package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
)

// TestReadMoonshotListing verifies context window, media input, and reasoning capability parsing.
func TestReadMoonshotListing(t *testing.T) {
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(`{"data": [
		{"id": "model-a", "object": "model", "owned_by": "moonshot", "context_length": 262144, "supports_image_in": true,
		 "supports_video_in": true, "supports_reasoning": true},
		{"id": "model-b", "object": "model", "supports_image_in": false, "supports_video_in": false, "supports_reasoning": false},
		{"id": "model-c", "object": "model"}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Data, Read)
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.Window != 262144 || !slices.Equal(a.Inputs, []string{"text", "image", "video"}) || !a.Reasoning.Known || !a.Reasoning.Takes {
		t.Fatalf("model-a = %+v", a)
	}
	if b := rows[1]; !slices.Equal(b.Inputs, []string{"text"}) || !b.Reasoning.Known || b.Reasoning.Takes {
		t.Fatalf("model-b = %+v", b)
	}
	if c := rows[2]; len(c.Inputs) != 0 || c.Reasoning.Known {
		t.Fatalf("model-c = %+v", c)
	}
}

// TestEndpoint verifies /v1/models path insertion for the coding endpoint and standard /models elsewhere.
func TestEndpoint(t *testing.T) {
	for base, want := range map[string]string{
		"https://api.kimi.com/coding":      "https://api.kimi.com/coding/v1/models",
		"https://api.kimi.com/coding/v1/":  "https://api.kimi.com/coding/v1/models",
		"https://platform.example.test/v1": "https://platform.example.test/v1/models",
		"http://api.kimi.com:8080/coding":  "http://api.kimi.com:8080/coding/models",
	} {
		if got := endpoint(base); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", base, got, want)
		}
	}
}
