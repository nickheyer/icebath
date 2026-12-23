package provider

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// settings returns OpenRouter-specific provider configuration settings.
func settings() []config.Setting {
	return []config.Setting{
		{Key: openrouterconfig.ResponseCache, Title: "Reuse answers", About: "Allow OpenRouter to return cached responses for identical requests.", Default: true},
		{Key: openrouterconfig.ResponseCacheTTL, Title: "Cache duration", About: "How long OpenRouter caches reusable responses.", Default: 300,
			Counts: "seconds", Least: config.Num(1), Most: config.Num(86400), Advanced: true},
		{Key: openrouterconfig.Routing, Title: "Routing", About: "Rules controlling which upstream providers OpenRouter may use.",
			Help:    "Supports only, ignore, order, sort, require_parameters, data_collection, and per-model overrides under models.",
			Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "rule", Name: "Rule name"}},
		{Key: openrouterconfig.MinCodingScore, Title: "Minimum coding score", About: "Minimum coding score threshold for Pareto router models.",
			Help:    "Sent on every request when set for OpenRouter models that route by coding score. Leave blank to omit.",
			Default: 0.0, Nullable: true, Least: config.Num(0), Most: config.Num(1), Advanced: true},
	}
}

// routingKeys lists the routing setting fields OpenRouter accepts.
var routingKeys = []string{"only", "ignore", "order", "sort", "require_parameters", "data_collection"}

// sorts lists valid provider.sort values accepted by OpenRouter.
var sorts = []string{"throughput", "latency", "price"}

// toolStreaming is the Anthropic beta header forwarded by OpenRouter to stream tool arguments.
const toolStreaming = "fine-grained-tool-streaming-2025-05-14"

// cacheHeader controls OpenRouter response caching per request.
const cacheHeader = "X-OpenRouter-Cache"

// setting returns the configured value for key, falling back to its default when unset.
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

// preferences merges global and model-specific routing rules, validates sort, and drops empty fields.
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

// extraBody builds OpenRouter request fields for session affinity, provider routing, and coding score filtering.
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

// defaultReasoning defaults to medium reasoning when the model supports reasoning and no level is specified.
func defaultReasoning(call *provider.Call) provider.Ask {
	if call.Facts.Reasoning.Takes {
		return *provider.Effort("medium")
	}
	return provider.Ask{}
}

// shape builds nested reasoning request fields mapped to the model's supported efforts.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.NestedReasoning(call.Facts, call.Ask), nil
}

// headers builds OpenRouter attribution, caching, and Anthropic beta headers.
// Fresh requests (such as empty-reply retries) and zero_retention requests always bypass the response cache.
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
