package models

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	novitaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Extra keys a listed row carries, for the API note.
const (
	// ExtraEndpoints is the list of NovitaAI API surfaces that serve the model, such as chat/completions and anthropic.
	ExtraEndpoints = "endpoints"
	// ExtraFeatures is the list of features NovitaAI names for the model, and ExtraTags its tags.
	ExtraFeatures = "features"
	ExtraTags     = "tags"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: novitaconfig.Name, Read: Read})
}

// Read takes the facts that only NovitaAI's listing states from one listed item: its kind, features, API surfaces and prices, with
// every context tier for a model billed by tiers.
func Read(item map[string]any, facts *provider.Facts) {
	extra := map[string]any{}
	switch kind := strings.ToLower(text(item["model_type"])); kind {
	case "chat", "llm":
		facts.Kind = "chat"
	case "embedding", "embeddings":
		facts.Kind = "embedding"
	case "rerank", "reranker":
		facts.Kind = "rerank"
	}
	if features, ok := item["features"].([]any); ok {
		named := words(features)
		extra[ExtraFeatures] = named
		facts.Tools = provider.TriOf(slices.Contains(named, "function-calling"))
		facts.Structured = provider.TriOf(slices.Contains(named, "structured-outputs"))
		if !facts.Reasoning.Known {
			facts.Reasoning.Known, facts.Reasoning.Takes = true, slices.Contains(named, "reasoning")
		}
	}
	if endpoints, ok := item["endpoints"].([]any); ok {
		named := words(endpoints)
		extra[ExtraEndpoints] = named
		// Only surfaces under the route's OpenAI compatible address count. The Anthropic compatible surface has its own address.
		for _, endpoint := range named {
			if api := provider.APIOfEndpoint(endpoint); api != "" && api != provider.ModeAnthropicMessages && !slices.Contains(facts.APIs, api) {
				facts.APIs = append(facts.APIs, api)
			}
		}
	}
	if tags := words(item["tags"]); len(tags) > 0 {
		extra[ExtraTags] = tags
	}
	if price := listedPrice(item); price != nil {
		facts.Price = price
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
}

// listedPrice returns the model's price in USD for a million tokens: the tiers chained by the prompt size each ends at for a model billed
// by tiers, otherwise its single price. nil when the item does not state a price in either form.
func listedPrice(item map[string]any) *provider.Price {
	if tiered, _ := item["is_tiered_billing"].(bool); tiered {
		configs, _ := item["tiered_billing_configs"].([]any)
		var first, last *provider.Price
		for _, raw := range configs {
			tier, _ := raw.(map[string]any)
			pricing, _ := tier["pricing"].(map[string]any)
			price := priced(pricing)
			if price == nil {
				return nil
			}
			if last == nil {
				first = price
			} else {
				last.Above = price
			}
			if end, ok := tier["max_tokens"].(float64); ok && end > 0 {
				price.Threshold = int(end)
			}
			last = price
		}
		if last != nil {
			last.Threshold = 0
		}
		return first
	}
	pricing, _ := item["pricing"].(map[string]any)
	return priced(pricing)
}

// priced returns the price from a pricing object with a decimal price for a million tokens in each entry. nil when it states
// neither an input nor an output price.
func priced(pricing map[string]any) *provider.Price {
	amount := func(key string) string {
		entry, _ := pricing[key].(map[string]any)
		decimal := strings.TrimSpace(text(entry["price_per_m_decimal"]))
		if _, ok := models.Rate(decimal); ok {
			return decimal
		}
		return ""
	}
	price := provider.Price{Input: amount("prompt"), Output: amount("completion"), CacheRead: amount("input_cache_read"),
		CacheWrite: amount("input_cache_write"), CacheWriteLong: amount("input_cache_write_1h"), URL: "https://novita.ai/pricing",
		Version: models.FromProvider}
	if price.Input == "" && price.Output == "" {
		return nil
	}
	return &price
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// words returns the non-empty lower case texts in a decoded list.
func words(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if word := strings.ToLower(strings.TrimSpace(text(item))); word != "" {
			out = append(out, word)
		}
	}
	return out
}
