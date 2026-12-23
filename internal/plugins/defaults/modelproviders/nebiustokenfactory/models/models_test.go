package models

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/models"
	nebiustokenfactoryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Read extracts context window, features, sampling parameters, and quantization from a verbose listing.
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

// target uses the verbose models URL for the default endpoint and appends /models for custom URLs.
func TestTarget(t *testing.T) {
	if got := target(""); got != nebiustokenfactoryconfig.ModelsURL {
		t.Fatalf("default target = %q", got)
	}
	if got := target("https://proxy.example.test/v1/"); got != "https://proxy.example.test/v1/models" {
		t.Fatalf("proxy target = %q", got)
	}
}
