package provider

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// settings returns an OpenRouter provider's settings beside its base URL and models.
func settings() []config.Setting {
	return []config.Setting{
		{Key: openrouterconfig.ResponseCache, Title: "Reuse answers", About: "Let OpenRouter reuse an identical earlier request's answer.", Default: true},
		{Key: openrouterconfig.ResponseCacheTTL, Title: "Cache duration", About: "How long OpenRouter keeps an answer it may reuse.", Default: 300,
			Counts: "seconds", Least: config.Num(1), Most: config.Num(86400), Advanced: true},
		{Key: openrouterconfig.Routing, Title: "Routing", About: "Rules for which providers behind OpenRouter may serve requests.",
			Help:    "Rules are only, ignore and order with lists of providers, sort, require_parameters, data_collection, and models with rules for one model.",
			Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "rule", Name: "Rule name"}},
		{Key: openrouterconfig.MinCodingScore, Title: "Least coding score", About: "Lowest coding score a routing model may pick a model with.",
			Help:    "Sent with every request while set, for OpenRouter's routing models that pick by coding score. Leave empty to send none.",
			Default: 0.0, Nullable: true, Least: config.Num(0), Most: config.Num(1), Advanced: true},
	}
}

// routingKeys lists the routing setting fields OpenRouter accepts.
var routingKeys = []string{"only", "ignore", "order", "sort", "require_parameters", "data_collection"}

// Sorts OpenRouter takes for its upstream providers
var sorts = []string{"throughput", "latency", "price"}

// toolStreaming is the Anthropic beta that streams tool arguments while they are written. OpenRouter passes it to Anthropic's API.
const toolStreaming = "fine-grained-tool-streaming-2025-05-14"

// Header that turns OpenRouter's response cache on or off for a request
const cacheHeader = "X-OpenRouter-Cache"

// setting returns the provider's setting value, or its default for a provider of another kind at OpenRouter's address, which has none of
// these settings.
func setting(call *provider.Call, key string) any {
	if value := call.Settings.Get(key); value != nil {
		return value
	}
	for _, s := range settings() {
		if s.Key == key {
			return s.Default
		}
	}
	return nil
}

// preferences returns the request's upstream routing: the routing setting with the model's own entry over it, the sort checked and the empty fields dropped
func preferences(routing map[string]any, model string) map[string]any {
	flat := map[string]any{}
	for _, key := range routingKeys {
		if v, ok := routing[key]; ok {
			flat[key] = v
		}
	}
	if byModel, ok := routing["models"].(map[string]any); ok {
		trimmed := strings.TrimSpace(model)
		variants := []string{trimmed, strings.ToLower(trimmed)}
		if i := strings.LastIndex(trimmed, "/"); i >= 0 {
			variants = append(variants, trimmed[i+1:], strings.ToLower(trimmed[i+1:]))
		}
		for _, variant := range variants {
			if entry, ok := byModel[variant].(map[string]any); ok {
				for key, value := range entry {
					if slices.Contains(routingKeys, key) {
						flat[key] = value
					}
				}
				break
			}
		}
	}
	if sort, ok := flat["sort"].(string); ok {
		value := strings.ToLower(strings.TrimSpace(sort))
		switch {
		case slices.Contains(sorts, value):
			flat["sort"] = value
		case value != "":
			log.Warn().Msgf("Ignoring invalid OpenRouter provider.sort value %s (allowed: latency, price, throughput)", strconv.Quote(sort))
			delete(flat, "sort")
		default:
			delete(flat, "sort")
		}
	} else {
		delete(flat, "sort")
	}
	if config.Truthy(flat["require_parameters"]) {
		flat["require_parameters"] = true
	} else {
		delete(flat, "require_parameters")
	}
	maps.DeleteFunc(flat, func(_ string, value any) bool { return !config.Truthy(value) })
	return flat
}

// extraBody returns the session the conversation's requests stick to, the routing preferences, and the coding score plugin while the
// Least coding score setting is set.
func extraBody(call *provider.Call) map[string]any {
	body := map[string]any{}
	if call.Affinity != "" {
		body["session_id"] = call.Affinity
	}
	routing, _ := call.Settings.Get(openrouterconfig.Routing).(map[string]any)
	if prefs := preferences(routing, call.Model); len(prefs) > 0 {
		body["provider"] = prefs
	}
	if call.Settings.Present(openrouterconfig.MinCodingScore) {
		if score := cast.ToFloat64(call.Settings.Get(openrouterconfig.MinCodingScore)); score >= 0 && score <= 1 {
			body["plugins"] = []any{map[string]any{"id": "pareto-router", "min_coding_score": score}}
		}
	}
	return body
}

// defaultReasoning asks for medium reasoning when a request asks none and a source says the model reasons.
func defaultReasoning(call *provider.Call) provider.Ask {
	if call.Facts.Reasoning.Takes {
		return *provider.Effort("medium")
	}
	return provider.Ask{}
}

// shape returns the reasoning object the ask wants, moved onto the efforts the listing states for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.NestedReasoning(call.Facts, call.Ask), nil
}

// headers returns OpenRouter's attribution and categories, its response cache when the settings turn it on, and the tool streaming beta that
// OpenRouter passes to Anthropic's API. A request that asks for a fresh answer, as a retry of an empty reply does, skips the response cache
// whatever the settings say, so the cache cannot hand back the empty reply again, and so does one whose data use limits ask that nothing of
// it is kept.
func headers(call *provider.Call) map[string]string {
	h := provider.Attribution()
	h["X-OpenRouter-Categories"] = "productivity,cli-agent"
	switch {
	case call.Fresh || keepsNothing(call.DataUse):
		h[cacheHeader] = "false"
	case cast.ToBool(setting(call, openrouterconfig.ResponseCache)):
		h[cacheHeader] = "true"
		if ttl := cast.ToInt(setting(call, openrouterconfig.ResponseCacheTTL)); ttl >= 1 && ttl <= 86400 {
			h["X-OpenRouter-Cache-TTL"] = strconv.Itoa(ttl)
		}
	}
	beta := call.Route.Headers["x-anthropic-beta"]
	if !strings.Contains(beta, toolStreaming) {
		h["x-anthropic-beta"] = strings.TrimPrefix(beta+","+toolStreaming, ",")
	}
	return h
}
