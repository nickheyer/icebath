package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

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

// NovitaAI's listing gives each model's kind, features, API surfaces, window, output cap and prices, every tier chained for a model billed
// by tiers.
func TestReadNovitaListing(t *testing.T) {
	rows := models.Rows(items(t, `{"data": [
		{"id": "vendor/model-a", "object": "model", "created": 1767225600, "display_name": "Model A", "model_type": "chat",
		 "context_size": 262144, "max_output_tokens": 65536, "input_modalities": ["text", "image"], "output_modalities": ["text"],
		 "features": ["serverless", "function-calling", "structured-outputs", "reasoning"],
		 "endpoints": ["chat/completions", "anthropic", "responses"],
		 "input_token_price_per_m": 3000, "output_token_price_per_m": 12000, "is_tiered_billing": false,
		 "pricing": {"prompt": {"price_per_m": 3000, "price_per_m_decimal": "0.3"}, "completion": {"price_per_m": 12000, "price_per_m_decimal": "1.2"},
		  "input_cache_read": {"price_per_m_decimal": "0.06"}}},
		{"id": "vendor/model-b", "object": "model", "model_type": "chat", "features": ["serverless"], "is_tiered_billing": true,
		 "tiered_billing_configs": [
		  {"min_tokens": 1, "max_tokens": 32000, "pricing": {"prompt": {"price_per_m_decimal": "0.1"}, "completion": {"price_per_m_decimal": "1"}}},
		  {"min_tokens": 32000, "max_tokens": 128000, "pricing": {"prompt": {"price_per_m_decimal": "0.2"}, "completion": {"price_per_m_decimal": "2"}}},
		  {"min_tokens": 128000, "max_tokens": 1000000, "pricing": {"prompt": {"price_per_m_decimal": "0.4"}, "completion": {"price_per_m_decimal": "4"}}}],
		 "pricing": {"prompt": {"price_per_m_decimal": "1"}, "completion": {"price_per_m_decimal": "1"}}}
	]}`), Read)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.Title != "Model A" || a.Kind != "chat" || a.Window != 262144 || a.MaxOutput != 65536 || !a.Takes("image") ||
		a.Tools != provider.Yes || a.Structured != provider.Yes || !a.Reasoning.Known || !a.Reasoning.Takes {
		t.Fatalf("model-a = %+v", a)
	}
	if !slices.Equal(a.APIs, []provider.APIMode{provider.ModeChatCompletions, provider.ModeCodexResponses}) {
		t.Fatalf("model-a APIs = %v", a.APIs)
	}
	if a.Price == nil || a.Price.Input != "0.3" || a.Price.Output != "1.2" || a.Price.CacheRead != "0.06" || a.Price.Above != nil {
		t.Fatalf("model-a price = %+v", a.Price)
	}
	b := rows[1]
	if b.Tools != provider.No || b.Reasoning.Takes {
		t.Fatalf("model-b = %+v", b)
	}
	price := b.Price
	if price == nil || price.Input != "0.1" || price.Threshold != 32000 || price.Above == nil || price.Above.Input != "0.2" ||
		price.Above.Threshold != 128000 || price.Above.Above == nil || price.Above.Above.Output != "4" || price.Above.Above.Threshold != 0 {
		t.Fatalf("model-b price = %+v", price)
	}
}
