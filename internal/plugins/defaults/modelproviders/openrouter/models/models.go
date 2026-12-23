package models

import (
	"cmp"
	"math/big"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Facts.Extra keys populated from OpenRouter model listing rows.
const (
	// ExtraDescription is the model description.
	ExtraDescription = "description"
	// ExtraTokenizer is architecture.tokenizer, the tokenizer family used by OpenRouter.
	ExtraTokenizer = "tokenizer"
	// ExtraInstructType is architecture.instruct_type, the model prompt format.
	ExtraInstructType = "instruct_type"
	// ExtraModerated is top_provider.is_moderated, indicating whether the primary upstream moderates requests.
	ExtraModerated = "is_moderated"
	// ExtraRequestLimits is per_request_limits, OpenRouter's per-request token limits.
	ExtraRequestLimits = "per_request_limits"
	// ExtraDefaults is default_parameters, containing the default sampling parameters from OpenRouter.
	ExtraDefaults = "default_parameters"
	// ExtraParameters is supported_parameters, the request parameters supported by the model.
	ExtraParameters = "supported_parameters"
	// ExtraPricing is the raw per-token pricing object from OpenRouter, including fields not mapped to Facts.Price (image, web_search, internal_reasoning).
	ExtraPricing = "pricing"
	// ExtraPriceVaries is true when OpenRouter lists a negative price (used for dynamic router models).
	ExtraPriceVaries = "price_varies"
	// ExtraExpires is expiration_date, the date OpenRouter stops serving the model.
	ExtraExpires = "expiration_date"
	// ExtraKnowledge is knowledge_cutoff, the model's training data cutoff date.
	ExtraKnowledge = "knowledge_cutoff"
)

// Register registers OpenRouter's public models listing.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: openrouterconfig.Name, URL: openrouterconfig.ModelsURL, Public: true, Read: Read})
}

// Read enriches facts with OpenRouter-specific metadata (Extra fields, pricing, expiration deprecation, and context length).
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
		log.Debug().Str("model", facts.ID).Msg("ignoring non-object pricing field in OpenRouter listing row")
		facts.Price = nil
	}
	if window, ok := top["context_length"].(float64); ok && window > 0 && facts.Window == 0 {
		facts.Window = int(window)
	}
}

// listedPrice converts OpenRouter per-token pricing to per-million-token USD strings, preserving zero rates and request fees.
// Negative rates return (nil, true) to indicate dynamic router pricing; invalid or missing prices return (nil, false).
func listedPrice(pricing map[string]any) (price *provider.Price, varies bool) {
	// read formats the first valid price among keys, scaled by scale.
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
			log.Debug().Str("price", key).Msg("ignoring non-numeric price in OpenRouter listing row")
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
