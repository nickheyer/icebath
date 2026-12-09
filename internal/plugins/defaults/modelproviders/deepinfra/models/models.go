package models

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// catalog lists DeepInfra's models from two listings. The OpenAI compatible listing at the provider's base URL states each model's
// surfaces, window, output limit and prices in its metadata. DeepInfra's own listing states each model's type and deprecation.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string { return []string{deepinfraconfig.Name} }

// List reads both listings and merges them by id. A fact in the OpenAI compatible listing wins, and a model that only DeepInfra's own
// listing has goes after the others. The route's key is sent when the route has a key, though both listings answer without one.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	base := strings.TrimRight(route.BaseURL, "/")
	if base == "" {
		base = deepinfraconfig.BaseURL
	}
	items, ok := models.Fetch(ctx, env.Config, route, base+"/models?filter=true")
	if !ok {
		return nil, false
	}
	rows := models.Rows(items, Read)
	return Merge(rows, native(ctx, env, route, base)), true
}

// Read takes the facts that only the OpenAI compatible listing's metadata states for a model: its title, window and output limit, the
// surface its tags name, and whether it sees images. The host reads the id and the prices. A model whose metadata is null is listed but
// not served, so it is hidden. Metadata in an unknown shape is logged and read as stating nothing.
func Read(item map[string]any, facts *provider.Facts) {
	raw, stated := item["metadata"]
	if !stated {
		return
	}
	if raw == nil {
		facts.Hidden = true
		return
	}
	metadata, ok := raw.(map[string]any)
	if !ok {
		log.Debug().Str("model", facts.ID).Msg("DeepInfra listed a model's metadata in an unknown shape, so it was not read")
		return
	}
	if title, ok := metadata["display_name"].(string); ok && strings.TrimSpace(title) != "" {
		facts.Title = strings.TrimSpace(title)
	}
	if window, ok := metadata["context_length"].(float64); ok && window > 0 {
		facts.Window = int(window)
	}
	if limit, ok := metadata["max_tokens"].(float64); ok && limit > 0 {
		facts.MaxOutput = int(limit)
	}
	tags := words(metadata["tags"])
	if kind := surface(tags); kind != "" {
		facts.Kind = kind
	}
	if slices.Contains(tags, "vision") {
		for _, input := range []string{"text", "image"} {
			if !slices.Contains(facts.Inputs, input) {
				facts.Inputs = append(facts.Inputs, input)
			}
		}
	}
	if slices.Contains(tags, "reasoning") {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, true
	}
}

// Model kinds that each surface tag in DeepInfra's listing names
var surfaces = map[string]string{"chat": "chat", "embed": "embedding", "image-gen": "image", "tts": "speech", "stt": "transcription",
	"video-gen": "video"}

// surface returns the model kind that the first surface tag stands for, chat when the chat tag is among several, empty when no tag stands
// for a kind.
func surface(tags []string) string {
	if slices.Contains(tags, "chat") {
		return surfaces["chat"]
	}
	for _, tag := range tags {
		if kind, ok := surfaces[tag]; ok {
			return kind
		}
	}
	return ""
}

// words returns a listed list's words in lower case. A value that is not a list gives an empty list.
func words(raw any) []string {
	list, _ := raw.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if word, ok := item.(string); ok && strings.TrimSpace(word) != "" {
			out = append(out, strings.ToLower(strings.TrimSpace(word)))
		}
	}
	return out
}

// native reads DeepInfra's own model listing at the host of the base URL. It returns nil when the listing can't be read or has an
// unknown shape, which is logged.
func native(ctx context.Context, env *models.Env, route provider.Route, base string) []provider.Facts {
	address, err := url.Parse(base)
	if err != nil || address.Scheme == "" || address.Host == "" {
		return nil
	}
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	for name, value := range route.ModelsKeyForm().Headers(route.APIKey) {
		headers[name] = value
	}
	target := address.Scheme + "://" + address.Host + "/models/list"
	data, err := models.GetJSON(ctx, env.Config, target, 8*time.Second, headers)
	if err != nil {
		log.Debug().Err(err).Str("address", target).Msg("DeepInfra's own model listing could not be read")
		return nil
	}
	items, ok := data.([]any)
	if object, isObject := data.(map[string]any); !ok && isObject {
		for _, key := range []string{"data", "models"} {
			if items, ok = object[key].([]any); ok {
				break
			}
		}
	}
	if !ok {
		log.Debug().Str("address", target).Msg("DeepInfra's own model listing answered in an unknown shape, so it was not read")
		return nil
	}
	return Native(items)
}

// Native returns what every item in DeepInfra's own model listing states: the id from model_name, the type, title, limits and prices
// the host reads, and the deprecation the item states.
func Native(items []any) []provider.Facts {
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		named := make(map[string]any, len(item)+1)
		for key, value := range item {
			named[key] = value
		}
		if id, ok := item["model_name"].(string); ok && strings.TrimSpace(id) != "" {
			named["id"] = strings.TrimSpace(id)
		}
		if _, ok := named["type"]; !ok {
			named["type"] = item["reported_type"]
		}
		facts, ok := models.Listed(named)
		if !ok {
			continue
		}
		switch deprecated := item["deprecated"].(type) {
		case bool:
			facts.Deprecated = facts.Deprecated || deprecated
		case float64:
			facts.Deprecated = facts.Deprecated || deprecated > 0
		case string:
			facts.Deprecated = facts.Deprecated || strings.TrimSpace(deprecated) != ""
		}
		rows = append(rows, facts)
	}
	return rows
}

// Merge returns the OpenAI compatible listing's rows, each filled from the row in DeepInfra's own listing that has the same id, then
// every row that only DeepInfra's own listing has.
func Merge(rows, own []provider.Facts) []provider.Facts {
	used := map[string]bool{}
	for i := range rows {
		if found, ok := models.Find(own, rows[i].ID); ok {
			rows[i].Fill(found)
			used[found.ID] = true
		}
	}
	for _, row := range own {
		if !used[row.ID] {
			rows = append(rows, row)
		}
	}
	return rows
}
