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
	// pageSize is the page size limit of Google's listing.
	pageSize = 1000
	// pagesRead is the page limit for one listing, so a reply that always gives a next page still ends.
	pagesRead = 50
	timeout   = 10 * time.Second
)

// Extra keys a listed row carries, for the kind's own hooks and the API note.
const (
	// ExtraMethods is the list of Google API methods the model serves, such as generateContent and countTokens.
	ExtraMethods = "methods"
	// ExtraVersion is Google's version name for the model.
	ExtraVersion = "version"
	// ExtraTemperature is the model's default temperature, and ExtraMaxTemperature is its temperature limit.
	ExtraTemperature    = "temperature"
	ExtraMaxTemperature = "max_temperature"
	// ExtraTopP and ExtraTopK are the model's default nucleus and top-k sampling values.
	ExtraTopP = "top_p"
	ExtraTopK = "top_k"
)

// listing reads Google's native models listing of the route's key.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{geminiconfig.Name}
}

// List returns every model Google lists for the key, following every page, with every fact each row states.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		base = geminiconfig.BaseURL
	}
	// The OpenAI compatible surface has the native listing at its parent path.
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
			log.Debug().Err(err).Str("url", route.Address.Put(base)+"/models").Msg("Google's model list could not be read")
			return nil, false
		}
		page, next, ok := Page(data)
		if !ok {
			log.Debug().Str("url", route.Address.Put(base)+"/models").Msg("Google's model list has neither a models nor a data array")
			return nil, false
		}
		rows = append(rows, page...)
		if token = next; token == "" {
			return rows, true
		}
	}
	log.Debug().Int("pages", pagesRead).Msg("Google's model list named a next page after the last page icebath reads")
	return rows, true
}

// Page returns the rows on one page from Google's models listing and the next page token, which is empty on the last page. A reply
// with a data array, from an OpenAI compatible proxy, is read as an OpenAI style listing. ok is false when the reply has neither array.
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

// Native returns the facts that an item in Google's native listing states. ok is false when the item has no name.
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

// kinded sets the model's kind from its methods: generateContent answers in text, embedding methods embed, predictLongRunning makes
// video and predict makes images. A model without any of these methods is hidden, because no request icebath sends can reach it.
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

// whole returns a positive whole number from a decoded JSON number.
func whole(v any) (int, bool) {
	n, ok := v.(float64)
	if !ok || n <= 0 {
		return 0, false
	}
	return int(n), true
}
