package models

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

const (
	// Maximum models requested per page.
	pageSize = 1000
	// Maximum pages fetched to guard against unbounded pagination.
	pagesRead = 50
	timeout   = 10 * time.Second
)

// Extra metadata keys stored on Gemini model entries.
const (
	// ExtraMethods stores supported Google API methods (such as generateContent).
	ExtraMethods = "methods"
	// ExtraVersion stores the model version string.
	ExtraVersion = "version"
	// ExtraTemperature and ExtraMaxTemperature store default and maximum sampling temperatures.
	ExtraTemperature    = "temperature"
	ExtraMaxTemperature = "max_temperature"
	// ExtraTopP and ExtraTopK are the model's default nucleus and top-k sampling values.
	ExtraTopP = "top_p"
	ExtraTopK = "top_k"
)

// listing fetches models from the Gemini API.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{geminiconfig.Name}
}

// List paginates through all available Gemini models for the configured route.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		base = geminiconfig.BaseURL
	}
	// Strip /openai suffix so OpenAI-compatible base URLs still hit the native models endpoint.
	base = strings.TrimSuffix(base, "/openai")
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli"),
		"X-Goog-Api-Client": provider.UserAgent("icebath-agent")}
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(headers, route.Headers)
	ctx = models.Routed(ctx, env.Config, route)
	var rows []provider.Facts
	token := ""
	for range pagesRead {
		query := url.Values{"pageSize": {strconv.Itoa(pageSize)}}
		if token != "" {
			query.Set("pageToken", token)
		}
		data, err := models.GetJSON(ctx, env.Config, base+"/models?"+query.Encode(), timeout, headers)
		if err != nil {
			log.Debug().Err(err).Str("url", route.Address.Put(base)+"/models").Msg("Failed to fetch Gemini model list")
			return nil, false
		}
		page, next, ok := Page(data)
		if !ok {
			log.Debug().Str("url", route.Address.Put(base)+"/models").Msg("Gemini model list response missing models and data arrays")
			return nil, false
		}
		rows = append(rows, page...)
		if token = next; token == "" {
			return rows, true
		}
	}
	log.Debug().Int("pages", pagesRead).Msg("Gemini model listing truncated at page limit")
	return rows, true
}

// Page parses one page from a native Gemini or OpenAI-compatible model listing, returning false if neither models nor data is present.
func Page(data any) (rows []provider.Facts, next string, ok bool) {
	reply, _ := data.(map[string]any)
	if items, native := reply["models"].([]any); native {
		for _, raw := range items {
			if item, isObject := raw.(map[string]any); isObject {
				if facts, read := Native(item); read {
					rows = append(rows, facts)
				}
			}
		}
		next, _ = reply["nextPageToken"].(string)
		return rows, strings.TrimSpace(next), true
	}
	if items, compatible := reply["data"].([]any); compatible {
		return models.Rows(items, nil), "", true
	}
	return nil, "", false
}

// Native parses a single model object from Google's native Gemini listing.
func Native(item map[string]any) (provider.Facts, bool) {
	name, _ := item["name"].(string)
	id := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "models/"))
	if id == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: id, Title: text(item["displayName"])}
	if base := strings.TrimPrefix(text(item["baseModelId"]), "models/"); base != "" && base != id {
		facts.Canonical = base
	}
	if limit, ok := whole(item["inputTokenLimit"]); ok {
		facts.Window, facts.MaxInput = limit, limit
	}
	if limit, ok := whole(item["outputTokenLimit"]); ok {
		facts.MaxOutput = limit
	}
	extra := map[string]any{}
	if raw, stated := item["supportedGenerationMethods"].([]any); stated {
		var methods []string
		for _, method := range raw {
			if word, isText := method.(string); isText && strings.TrimSpace(word) != "" {
				methods = append(methods, strings.TrimSpace(word))
			}
		}
		extra[ExtraMethods] = methods
		kinded(&facts, methods)
		facts.Caching = provider.TriOf(slices.Contains(methods, "createCachedContent"))
	}
	if thinking, stated := item["thinking"].(bool); stated {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, thinking
	}
	if temperature, stated := item["temperature"].(float64); stated {
		facts.Temperature = provider.Yes
		extra[ExtraTemperature] = temperature
	}
	for key, field := range map[string]string{ExtraMaxTemperature: "maxTemperature", ExtraTopP: "topP", ExtraTopK: "topK"} {
		if value, stated := item[field].(float64); stated {
			extra[key] = value
		}
	}
	if version := text(item["version"]); version != "" {
		extra[ExtraVersion] = version
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
	return facts, true
}

// kinded assigns the model kind from supportedGenerationMethods and hides models with no supported method.
func kinded(facts *provider.Facts, methods []string) {
	switch {
	case slices.Contains(methods, "generateContent"):
		facts.Kind = "chat"
	case slices.Contains(methods, "embedContent") || slices.Contains(methods, "embedText") || slices.Contains(methods, "batchEmbedContents"):
		facts.Kind = "embedding"
	case slices.Contains(methods, "predictLongRunning"):
		facts.Kind = "video"
	case slices.Contains(methods, "predict"):
		facts.Kind = "image"
	default:
		facts.Hidden = true
	}
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// whole extracts a positive integer from a decoded JSON number.
func whole(v any) (int, bool) {
	n, ok := v.(float64)
	if !ok || n <= 0 {
		return 0, false
	}
	return int(n), true
}
