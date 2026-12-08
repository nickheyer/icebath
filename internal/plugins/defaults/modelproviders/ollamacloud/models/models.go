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

// Extra keys a listed row carries, for the API note.
const (
	// ExtraFamily is the model family Ollama names, ExtraFamilies every family it names, ExtraParameters the parameter count as text,
	// ExtraQuantization the quantization level, ExtraFormat the weight format and ExtraParent the model it was made from.
	ExtraFamily       = "family"
	ExtraFamilies     = "families"
	ExtraParameters   = "parameter_size"
	ExtraQuantization = "quantization"
	ExtraFormat       = "format"
	ExtraParent       = "parent_model"
	// ExtraSize is the model's size in bytes, ExtraModified when Ollama last changed it, and ExtraDigest its digest.
	ExtraSize     = "size_bytes"
	ExtraModified = "modified_at"
	ExtraDigest   = "digest"
	// ExtraCapabilities is the list of abilities Ollama names for the model, such as completion, tools, thinking and vision.
	ExtraCapabilities = "capabilities"
)

const (
	timeout = 8 * time.Second
	// shows is how many show requests run at once while a listing is read.
	shows = 8
)

// listing reads Ollama Cloud's models: its tags listing, the reasoning levels and windows from its OpenAI compatible listing, and each
// model's show reply.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

// ProbeServer detects whether an unclaimed local endpoint speaks Ollama's API.
func (listing) ProbeServer(ctx context.Context, cfg *config.Config, base, key string) (string, bool, bool) {
	status, body, _, err := models.ProbeGet(ctx, cfg, models.ServerRoot(base)+"/api/tags", models.Bearer(key), 2*time.Second, false)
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

// List returns every model Ollama Cloud lists, in its order, with every fact that its listings and each model's show reply state.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != ollamacloudconfig.Name {
		return nil, false
	}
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

// tags returns the rows in Ollama's tags listing at the root. ok is false when it can't be read.
func tags(ctx context.Context, env *models.Env, root string) ([]provider.Facts, bool) {
	items, ok := models.Fetch(ctx, env.Config, env.Route, root+"/api/tags")
	if !ok {
		return nil, false
	}
	return models.Rows(items, Tag), true
}

// Tag takes what one item in Ollama's tags listing states beside the generic fields: the model's details, its size and when it
// changed. A model without completion or embedding in its abilities can't serve any request icebath sends, so it is hidden.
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

// openAI returns the rows in Ollama's OpenAI compatible listing at the root: the models array rows, which state each model's window,
// input and reasoning levels, and the data array rows. ok is false when it can't be read.
func openAI(ctx context.Context, env *models.Env, root string) (described, data []provider.Facts, ok bool) {
	route := env.Route
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if key := strings.TrimSpace(route.APIKey); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	maps.Copy(headers, route.Headers)
	reply, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, root+"/v1/models", timeout, headers)
	if err != nil {
		return nil, nil, false
	}
	object, _ := reply.(map[string]any)
	items, hasModels := object["models"].([]any)
	listed, hasData := object["data"].([]any)
	if !hasModels && !hasData {
		log.Debug().Str("url", route.Address.Put(root)+"/v1/models").Msg("Ollama's OpenAI compatible model list has neither a models nor a data array")
		return nil, nil, false
	}
	return models.Rows(items, nil), models.Rows(listed, nil), true
}

// shown fills every row that serves requests with the facts from the model's show reply, a few models at a time.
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

// words returns the non-empty lower case texts in a decoded list.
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
