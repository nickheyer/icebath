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

// catalog combines DeepInfra's OpenAI-compatible listing with its native /models/list endpoint.
type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string { return []string{deepinfraconfig.Name} }

// List fetches both DeepInfra listings and merges them by model ID, preferring OpenAI-compatible metadata.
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

// Read extracts display name, limits, tags, and capabilities from a DeepInfra model's metadata field.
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
		log.Debug().Str("model", facts.ID).Msg("Ignoring DeepInfra model metadata with unexpected type")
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

// surfaces returns the internal model kind of a DeepInfra surface tag, or false if the tag names none.
func surfaces(tag string) (string, bool) {
	switch tag {
	case "chat":
		return "chat", true
	case "embed":
		return "embedding", true
	case "image-gen":
		return "image", true
	case "tts":
		return "speech", true
	case "stt":
		return "transcription", true
	case "video-gen":
		return "video", true
	}
	return "", false
}

// surface maps DeepInfra tags to a model kind, preferring "chat" when present.
func surface(tags []string) string {
	if slices.Contains(tags, "chat") {
		kind, _ := surfaces("chat")
		return kind
	}
	for _, tag := range tags {
		if kind, ok := surfaces(tag); ok {
			return kind
		}
	}
	return ""
}

// words extracts trimmed, lowercased strings from a JSON array.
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

// native fetches DeepInfra's /models/list endpoint and parses its model entries.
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
		log.Debug().Err(err).Str("address", target).Msg("Failed to fetch DeepInfra native model listing")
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
		log.Debug().Str("address", target).Msg("Unexpected shape in DeepInfra native model listing")
		return nil
	}
	return Native(items)
}

// Native parses entries from DeepInfra's /models/list response into provider.Facts.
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

// Merge enriches primary listing rows with matching native entries and appends any remaining native models.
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
