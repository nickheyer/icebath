// Package models lists the local models for the models host: the models of the folder icebath's own server runs, and the models a
// llama.cpp server a user runs lists, each with the facts its file or the server states.
package models

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/models"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/gguf"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Carrier is the reply field llama.cpp's server puts a model's reasoning in.
const Carrier = "reasoning_content"

// lister is the models.Lister of the local models.
type lister struct {
	engine *engine.Engine
}

func Register(registry *models.Registry, e *engine.Engine) {
	registry.Register(lister{engine: e})
}

// own reports whether the route goes to icebath's own server rather than one a user runs.
func (l lister) own(route provider.Route) bool {
	return route.BaseURL == "" || l.engine.Managed(route.BaseURL)
}

// List returns a row for every model of the route's server. For icebath's own server, every model of the folder, with the window it can
// grow to on this computer, the abilities its chat template shows, image input where a projector is beside it, and the Hugging Face
// repository it was downloaded from. For a server a user runs, every model it lists, with the windows it states and the abilities of the
// chat template it reports for each.
func (l lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != llamacppconfig.Name {
		return nil, false
	}
	if l.own(route) {
		return l.folder(), true
	}
	rows, ok := env.Host.Endpoint(ctx, env.Config, route)
	if !ok {
		return nil, false
	}
	headers := map[string]string{"User-Agent": provider.UserAgent("icebath-cli")}
	if key := strings.TrimSpace(route.APIKey); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	root := strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1")
	for i := range rows {
		row := &rows[i]
		if row.Kind == "" {
			row.Kind = "chat"
		}
		row.Price = &provider.Price{Input: "0", Output: "0"}
		data, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config,
			root+"/props?model="+url.QueryEscape(row.ID)+"&autoload=false", 3*time.Second, headers)
		if err != nil {
			continue
		}
		props, _ := data.(map[string]any)
		template, _ := props["chat_template"].(string)
		abilities(row, gguf.Probe(template))
		if caps, ok := props["chat_template_caps"].(map[string]any); ok {
			if tools, stated := caps["supports_tools"].(bool); stated {
				row.Tools = provider.TriOf(tools)
			}
		}
		if settings, ok := props["default_generation_settings"].(map[string]any); ok {
			if n, ok := settings["n_predict"].(float64); ok && n > 0 {
				row.MaxOutput = int(n)
			}
		}
	}
	return rows, true
}

// folder returns a row for every model of the folder icebath's own server runs. A model whose architecture the engine in use refused is
// hidden until the engine is updated.
func (l lister) folder() []provider.Facts {
	b := l.engine.Budget(true)
	var rows []provider.Facts
	for _, m := range l.engine.Models() {
		if m.Problem != "" {
			continue
		}
		row := provider.Facts{ID: m.ID, Title: m.Facts.Name, Kind: "chat", Repo: m.Repo, Inputs: []string{"text"}, Outputs: []string{"text"},
			Price: &provider.Price{Input: "0", Output: "0"}, Hidden: m.Needs != ""}
		if m.Facts.Embeds {
			row.Kind, row.Outputs = "embedding", []string{"embedding"}
		}
		if m.Facts.Projector {
			row.Inputs = append(row.Inputs, "image")
		}
		if m.Needs == "" {
			row.Window = l.engine.Reach(m, b)
		}
		abilities(&row, m.Facts.Abilities)
		rows = append(rows, row)
	}
	return rows
}

// abilities sets the facts that rendering a model's chat template showed: whether it takes tools, whether it thinks, its switch of
// thinking and the efforts it takes. Nothing is set for a template that did not render.
func abilities(row *provider.Facts, a gguf.Abilities) {
	if !a.Known {
		return
	}
	row.Tools = provider.TriOf(a.Tools)
	row.Reasoning = provider.Reasoning{Known: true, Takes: a.Thinks, Toggle: a.Toggle, Efforts: a.Efforts, Carrier: Carrier}
}
