package models

import (
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
	nebiustokenfactoryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The verbose listing gives each model's window, features, sampling parameters and quantization.
func TestReadVerboseListing(t *testing.T) {
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(`{"data": [
		{"id": "vendor/model-a", "object": "model", "name": "Model A", "context_length": 131072, "quantization": "fp8",
		 "features": ["function_calling", "json_mode", "reasoning", "vision"], "supported_sampling_parameters": ["temperature", "top_p"]},
		{"id": "vendor/model-b", "object": "model", "features": []}
	]}`), &reply); err != nil {
		t.Fatal(err)
	}
	rows := models.Rows(reply.Data, Read)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.Title != "Model A" || a.Window != 131072 || a.Tools != provider.Yes || a.Structured != provider.Yes || !a.Reasoning.Takes ||
		!a.Takes("image") || a.Temperature != provider.Yes || a.Extra[ExtraQuantization] != "fp8" {
		t.Fatalf("model-a = %+v", a)
	}
	if b := rows[1]; b.Tools != provider.No || b.Structured != provider.No || !b.Reasoning.Known || b.Reasoning.Takes {
		t.Fatalf("model-b = %+v", b)
	}
}

// Nebius's own endpoint is listed verbosely, any other address at its models path.
func TestTarget(t *testing.T) {
	if got := target(""); got != nebiustokenfactoryconfig.ModelsURL {
		t.Fatalf("target of the default = %q", got)
	}
	if got := target("https://proxy.example.test/v1/"); got != "https://proxy.example.test/v1/models" {
		t.Fatalf("target of a proxy = %q", got)
	}
}
