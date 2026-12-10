package models

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	ollamacloudconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/ollamacloud/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Extra metadata keys extracted from Ollama model listings.
const (
	// Model architecture and quantization metadata keys from Ollama /api/tags.
	ExtraFamily       = "family"
	ExtraFamilies     = "families"
	ExtraParameters   = "parameter_size"
	ExtraQuantization = "quantization"
	ExtraFormat       = "format"
	ExtraParent       = "parent_model"
	// Storage size, modification timestamp, and content digest keys from Ollama /api/tags.
	ExtraSize     = "size_bytes"
	ExtraModified = "modified_at"
	ExtraDigest   = "digest"
	// ExtraCapabilities lists model capabilities reported by Ollama (e.g., completion, tools, thinking, vision).
	ExtraCapabilities = "capabilities"
)

const (
	timeout = 8 * time.Second
	// shows limits concurrent /api/show requests while enriching a model listing.
	shows = 8
)

// listing fetches Ollama Cloud models from /api/tags, /v1/models, and per-model /api/show.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{ollamacloudconfig.Name}
}

// ProbeServer checks whether an endpoint implements the Ollama API.
func (listing) ProbeServer(ctx context.Context, cfg *config.Config, base string, headers map[string]string) (string, bool, bool) {
	status, body, _, err := models.ProbeGet(ctx, cfg, models.ServerRoot(base)+"/api/tags", headers, 2*time.Second, false)
	if err != nil {
		return "", false, models.ConnectTimeout(err)
	}
	if status == http.StatusOK {
		var payload map[string]any
		if json.Unmarshal(body, &payload) == nil {
			if _, ok := payload["models"]; ok {
				return "ollama", true, false
			}
		}
	}
	return "", false, false
}

// ProbeModel reads model facts from an Ollama server via /api/show.
func (listing) ProbeModel(ctx context.Context, env *models.Env, serverKind string) (provider.Facts, bool) {
	if serverKind != "ollama" {
		return provider.Facts{}, false
	}
	return env.Host.OllamaShow(ctx, env.Config, env.Route)
}

// List combines /api/tags, /v1/models, and /api/show data for all Ollama Cloud models.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		base = ollamacloudconfig.BaseURL
	}
	root := strings.TrimSuffix(base, "/v1")
	rows, tagged := tags(ctx, env, root)
	compatible, data, listed := openAI(ctx, env, root)
	if !tagged {
		rows = data
	}
	if !tagged && !listed {
		return nil, false
	}
	for i := range rows {
		if extra, ok := models.Find(compatible, rows[i].ID); ok {
			rows[i].Fill(extra)
		}
	}
	shown(ctx, env, rows)
	return rows, true
}

// tags fetches and parses /api/tags under root, returning false if the request fails.
func tags(ctx context.Context, env *models.Env, root string) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, root+"/api/tags")
	if !ok {
		return nil, false
	}
	return models.Rows(items, Tag), true
}

// Tag extracts details, size, digest, and capabilities from an /api/tags entry, hiding models without completion or embedding support.
func Tag(item map[string]any, facts *provider.Facts) {
	extra := map[string]any{}
	details, _ := item["details"].(map[string]any)
	for key, field := range map[string]string{ExtraFamily: "family", ExtraParameters: "parameter_size", ExtraQuantization: "quantization_level",
		ExtraFormat: "format", ExtraParent: "parent_model"} {
		if value := text(details[field]); value != "" {
			extra[key] = value
		}
	}
	if families := words(details["families"]); len(families) > 0 {
		extra[ExtraFamilies] = families
	}
	if size, ok := item["size"].(float64); ok && size > 0 {
		extra[ExtraSize] = int64(size)
	}
	for key, field := range map[string]string{ExtraModified: "modified_at", ExtraDigest: "digest"} {
		if value := text(item[field]); value != "" {
			extra[key] = value
		}
	}
	if capabilities, ok := item["capabilities"].([]any); ok {
		named := words(capabilities)
		extra[ExtraCapabilities] = named
		if !slices.Contains(named, "completion") && !slices.Contains(named, "embedding") {
			facts.Hidden = true
		}
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
}

// openAI fetches /v1/models under root, returning both the rich models array and the standard data array.
func openAI(ctx context.Context, env *models.Env, root string) (described, data []provider.Facts, ok bool) {
	route := env.Route
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(headers, route.Headers)
	reply, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, root+"/v1/models", timeout, headers)
	if err != nil {
		return nil, nil, false
	}
	object, _ := reply.(map[string]any)
	items, hasModels := object["models"].([]any)
	listed, hasData := object["data"].([]any)
	if !hasModels && !hasData {
		log.Debug().Str("url", route.Address.Put(root)+"/v1/models").Msg("Ollama /v1/models response missing models and data arrays")
		return nil, nil, false
	}
	return models.Rows(items, nil), models.Rows(listed, nil), true
}

// shown concurrently enriches visible model rows with /api/show metadata.
func shown(ctx context.Context, env *models.Env, rows []provider.Facts) {
	var wait sync.WaitGroup
	slots := make(chan struct{}, shows)
	for i := range rows {
		if rows[i].Hidden {
			continue
		}
		wait.Add(1)
		slots <- struct{}{}
		go func(row *provider.Facts) {
			defer func() { <-slots; wait.Done() }()
			route := env.Route
			route.Model = row.ID
			if facts, ok := env.Host.OllamaShow(ctx, env.Config, route); ok {
				row.Fill(facts)
			}
		}(&rows[i])
	}
	wait.Wait()
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// words returns trimmed, lowercase non-empty strings from a decoded JSON array.
func words(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if word := strings.ToLower(text(item)); word != "" {
			out = append(out, word)
		}
	}
	return out
}
