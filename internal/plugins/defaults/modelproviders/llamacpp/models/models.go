package models

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The models of the local models: those of the folder for icebath's own server, those a server a person runs lists for theirs
type catalog struct {
	engine *engine.Engine
}

func Register(registry *models.Registry, e *engine.Engine) {
	registry.Register(catalog{engine: e})
}

// Whether the route goes to icebath's own server rather than one a person runs
func (c catalog) own(route provider.Route) bool {
	return route.BaseURL == "" || c.engine.Managed(route.BaseURL)
}

// Headers of a request to a server a person runs, with its key where it has one
func headers(route provider.Route) map[string]string {
	out := map[string]string{"User-Agent": provider.UserAgent("icebath-cli")}
	if key := strings.TrimSpace(route.APIKey); key != "" {
		out["Authorization"] = "Bearer " + key
	}
	return out
}

func (c catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != llamacppconfig.Name {
		return nil, false
	}
	if c.own(route) {
		ids := []string{}
		for _, model := range c.engine.Models() {
			if model.Problem == "" {
				ids = append(ids, model.ID)
			}
		}
		return ids, true
	}
	data, err := models.GetJSON(ctx, cfg, strings.TrimRight(route.BaseURL, "/")+"/models", 5*time.Second, headers(route))
	if err != nil {
		return nil, false
	}
	document, _ := data.(map[string]any)
	entries, _ := document["data"].([]any)
	ids := []string{}
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		if id, _ := entry["id"].(string); strings.TrimSpace(id) != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, true
}

// Window of a model of icebath's own server: the one it can grow to on this computer, which its file and the memory decide
func (c catalog) ContextLength(_ context.Context, env *models.Env) (int, bool) {
	if env.Route.Spec != llamacppconfig.Name || !c.own(env.Route) {
		return 0, false
	}
	model, ok := c.engine.Model(env.Route.Model)
	if !ok || model.Problem != "" {
		return 0, false
	}
	window := c.engine.Reach(model, c.engine.Budget(true))
	return window, window > 0
}

// A model of the folder that sees images, the route's own first when it does, for side jobs on pictures
func (c catalog) VisionModel(_ context.Context, env *models.Env) (string, bool) {
	if env.Route.Spec != llamacppconfig.Name || !c.own(env.Route) {
		return "", false
	}
	var seeing []string
	for _, model := range c.engine.Models() {
		if model.Problem == "" && model.Facts.Projector {
			seeing = append(seeing, model.ID)
		}
	}
	if slices.Contains(seeing, env.Route.Model) {
		return env.Route.Model, true
	}
	if len(seeing) == 0 {
		return "", true
	}
	return seeing[0], true
}

// Whether a model thinks before it answers and the efforts it takes, read from its chat template: the file's for icebath's own server,
// the one a server a person runs reports for theirs
func (c catalog) Thinking(ctx context.Context, env *models.Env) (provider.Thinking, bool) {
	route := env.Route
	if route.Spec != llamacppconfig.Name {
		return provider.Thinking{}, false
	}
	template := ""
	if c.own(route) {
		model, ok := c.engine.Model(route.Model)
		if !ok || model.Problem != "" {
			return provider.Thinking{}, false
		}
		template = model.Facts.Template
	} else {
		root := strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1")
		data, err := models.GetJSON(ctx, env.Config, root+"/props?model="+url.QueryEscape(route.Model), 3*time.Second, headers(route))
		if err != nil {
			return provider.Thinking{}, false
		}
		props, _ := data.(map[string]any)
		if template, _ = props["chat_template"].(string); template == "" {
			return provider.Thinking{}, false
		}
	}
	return provider.Thinking{Known: true, Takes: gguf.Thinks(template), Efforts: gguf.Efforts(template)}, true
}
