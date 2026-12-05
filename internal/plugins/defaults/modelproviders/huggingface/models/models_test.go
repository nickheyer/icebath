package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// items returns the items of a router models reply fixture.
func items(t *testing.T, raw string) []any {
	t.Helper()
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.Data
}

// fixture lists a model two live providers serve, which differ in window, output cap and structured output and agree on tools and
// price, and a model with no live provider.
const fixture = `{"object": "list", "data": [
	{"id": "vendor/model-a", "object": "model", "created": 1767225600, "owned_by": "vendor",
	 "architecture": {"input_modalities": ["text", "image"], "output_modalities": ["text"]},
	 "reasoning": {"mandatory": false, "default_enabled": true, "supported_efforts": ["none", "low", "high"], "default_effort": "high"},
	 "providers": [
	  {"provider": "host-one", "status": "live", "context_length": 262144, "max_completion_tokens": 65536, "supports_tools": true,
	   "supports_structured_output": true, "quantization": "fp8", "first_token_latency_ms": 500, "is_model_author": false,
	   "supported_parameters": ["temperature", "tools", "reasoning_effort"], "pricing": {"input": 0.5, "output": 1.5}},
	  {"provider": "host-two", "status": "live", "context_length": 131072, "max_completion_tokens": 32768, "supports_tools": true,
	   "supports_structured_output": false, "supported_parameters": ["temperature", "tools"], "pricing": {"input": 0.5, "output": 1.5}},
	  {"provider": "host-three", "status": "staging", "context_length": 8192}]},
	{"id": "vendor/model-b", "object": "model", "providers": [{"provider": "host-one", "status": "error"}]}
]}`

// A model's row states what every live provider has in common, and each live provider has a hidden row of its own facts.
func TestRowsAggregateProviders(t *testing.T) {
	rows := Rows(items(t, fixture))
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	if !slices.Equal(ids, []string{"vendor/model-a", "vendor/model-a:host-one", "vendor/model-a:host-two", "vendor/model-b"}) {
		t.Fatalf("ids = %v", ids)
	}
	a := rows[0]
	if a.Repo != "vendor/model-a" || a.Hidden || a.Window != 131072 || a.MaxOutput != 32768 || a.Tools != provider.Yes ||
		a.Structured != provider.Unknown || a.Temperature != provider.Yes || !a.Takes("image") {
		t.Fatalf("model-a = %+v", a)
	}
	if a.Price == nil || a.Price.Input != "0.5" || a.Price.Output != "1.5" {
		t.Fatalf("model-a price = %+v", a.Price)
	}
	if !a.Reasoning.Takes || !a.Reasoning.Toggle || a.Reasoning.Default != "high" || a.Extra[ExtraReasoningOn] != true {
		t.Fatalf("model-a reasoning = %+v, extra %v", a.Reasoning, a.Extra)
	}
	if !slices.Equal(a.Extra[ExtraProviders].([]string), []string{"host-one", "host-two"}) {
		t.Fatalf("model-a providers = %v", a.Extra[ExtraProviders])
	}
	one := rows[1]
	if !one.Hidden || one.Canonical != "vendor/model-a" || one.Repo != "vendor/model-a" || one.Window != 262144 || one.MaxOutput != 65536 ||
		one.Structured != provider.Yes || !one.Reasoning.Takes || one.Extra[ExtraQuantization] != "fp8" || one.Extra[ExtraLatency] != 500.0 {
		t.Fatalf("model-a:host-one = %+v", one)
	}
	if two := rows[2]; two.Structured != provider.No || two.Reasoning.Takes || two.Window != 131072 {
		t.Fatalf("model-a:host-two = %+v", two)
	}
	if b := rows[3]; !b.Hidden || b.Window != 0 {
		t.Fatalf("model-b = %+v", b)
	}
}
