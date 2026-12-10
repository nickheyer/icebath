package models

import (
	"cmp"
	"math/big"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Facts.Extra keys that an OpenRouter listing row fills, each with its listing field.
const (
	// ExtraDescription is the model's description.
	ExtraDescription = "description"
	// ExtraTokenizer is architecture.tokenizer, the tokenizer family OpenRouter counts the model's tokens with.
	ExtraTokenizer = "tokenizer"
	// ExtraInstructType is architecture.instruct_type, the model's prompt format.
	ExtraInstructType = "instruct_type"
	// ExtraModerated is top_provider.is_moderated, whether the first upstream moderates requests.
	ExtraModerated = "is_moderated"
	// ExtraRequestLimits is per_request_limits, the token limits OpenRouter puts on one request.
	ExtraRequestLimits = "per_request_limits"
	// ExtraDefaults is default_parameters, the sampling parameters OpenRouter sends when a request sets none.
	ExtraDefaults = "default_parameters"
	// ExtraParameters is supported_parameters, the request parameters the model takes.
	ExtraParameters = "supported_parameters"
	// ExtraPricing is pricing, every price OpenRouter lists for the model, per token, including those Facts.Price has no field for, such
	// as image, web_search and internal_reasoning.
	ExtraPricing = "pricing"
	// ExtraPriceVaries is true when the listing gives a negative price. OpenRouter gives one for a routing model, because its price depends
	// on the routed model.
	ExtraPriceVaries = "price_varies"
	// ExtraExpires is expiration_date, the day OpenRouter stops serving the model.
	ExtraExpires = "expiration_date"
	// ExtraKnowledge is knowledge_cutoff, the date the model's training data ends.
	ExtraKnowledge = "knowledge_cutoff"
)

// Register registers OpenRouter's public models listing.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: openrouterconfig.Name, URL: openrouterconfig.ModelsURL, Public: true, Read: Read})
}

// Read adds to the facts models.Listed takes from an OpenRouter listing item the facts only OpenRouter states: its descriptive fields under
// Facts.Extra, a varying price as unknown, and a model with an expiration date as deprecated.
func Read(item map[string]any, facts *provider.Facts) {
	extra := func(key string, value any) {
		if value == nil {
			return
		}
		if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
			return
		}
		if facts.Extra == nil {
			facts.Extra = map[string]any{}
		}
		facts.Extra[key] = value
	}
	architecture, _ := item["architecture"].(map[string]any)
	top, _ := item["top_provider"].(map[string]any)
	extra(ExtraDescription, item["description"])
	extra(ExtraTokenizer, architecture["tokenizer"])
	extra(ExtraInstructType, architecture["instruct_type"])
	extra(ExtraModerated, top["is_moderated"])
	extra(ExtraRequestLimits, item["per_request_limits"])
	extra(ExtraDefaults, item["default_parameters"])
	extra(ExtraParameters, item["supported_parameters"])
	extra(ExtraExpires, item["expiration_date"])
	extra(ExtraKnowledge, item["knowledge_cutoff"])
	if expires, ok := item["expiration_date"].(string); ok && strings.TrimSpace(expires) != "" {
		facts.Deprecated = true
	}
	switch pricing := item["pricing"].(type) {
	case map[string]any:
		extra(ExtraPricing, pricing)
		price, varies := listedPrice(pricing)
		facts.Price = price
		if varies {
			extra(ExtraPriceVaries, true)
		}
	case nil:
	default:
		log.Debug().Str("model", facts.ID).Msg("An OpenRouter listing row has pricing that is not an object, so its price was left out")
		facts.Price = nil
	}
	if window, ok := top["context_length"].(float64); ok && window > 0 && facts.Window == 0 {
		facts.Window = int(window)
	}
}

// listedPrice returns the price OpenRouter lists for a model: its per token prices for a million tokens, its request price unchanged, and a
// stated zero kept as 0 so a free model reads as free. The price is nil, and varies is true, when a price is negative, because OpenRouter
// gives a negative price for a routing model. It is nil when no price is stated, and when the request price is no price, since leaving
// out the fee would bill each request too little.
func listedPrice(pricing map[string]any) (price *provider.Price, varies bool) {
	// read returns the price under the first of the keys that states one
	read := func(scale int64, keys ...string) string {
		var key, text string
		for _, key = range keys {
			if text = strings.TrimSpace(models.Scalar(pricing[key])); text != "" {
				break
			}
		}
		if text == "" {
			return ""
		}
		value, ok := models.Rate(text)
		if !ok {
			if n, err := strconv.ParseFloat(text, 64); err == nil && n < 0 {
				varies = true
				return ""
			}
			log.Debug().Str("price", key).Msg("An OpenRouter listing row has a price that is not a usable number, so it was left out")
			return ""
		}
		written := strings.TrimRight(value.Mul(value, big.NewRat(scale, 1)).FloatString(12), "0")
		return cmp.Or(strings.TrimSuffix(written, "."), "0")
	}
	listed := provider.Price{Input: read(1_000_000, "prompt"), Output: read(1_000_000, "completion"),
		CacheRead: read(1_000_000, "cache_read", "cached_prompt", "input_cache_read"), CacheWrite: read(1_000_000, "cache_write", "cache_creation",
			"input_cache_write"), CacheWriteLong: read(1_000_000, "cache_write_1h", "input_cache_write_1h"), Request: read(1, "request"),
		URL: "https://openrouter.ai/models", Version: models.FromProvider}
	fee := strings.TrimSpace(models.Scalar(pricing["request"])) != ""
	if varies || fee && listed.Request == "" || listed.Input == "" && listed.Output == "" && listed.Request == "" {
		return nil, varies
	}
	return &listed, false
}
