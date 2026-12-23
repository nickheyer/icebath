package transport

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Cache TTL for Codex model listings.
const modelsKept = 10 * time.Minute

// offered caches the model list fetched for a profile.
type offered struct {
	rows []provider.Facts
	at   time.Time
}

// modelLists caches Codex model listings keyed by profile name.
type modelLists struct {
	mu   sync.Mutex
	held map[string]offered
}

// Format returns provider.ModeCodexAppServer so Codex handles model discovery for its routes.
func (c *Codex) Format() provider.APIMode {
	return provider.ModeCodexAppServer
}

// Kinds returns nil so Codex handles all provider specs routed through ModeCodexAppServer.
func (c *Codex) Kinds() []string {
	return nil
}

// List returns models offered by Codex when using Codex's own sign-in, or false to fall back to provider listing.
func (c *Codex) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	cfg, route := env.Config, env.Route
	if route.Mode != provider.ModeCodexAppServer || cfg.GetString(codexappconfig.SignIn) != codexappconfig.ByCodex {
		return nil, false
	}
	c.lists.mu.Lock()
	if kept, ok := c.lists.held[cfg.Profile()]; ok && time.Since(kept.at) < modelsKept && !env.Refresh {
		c.lists.mu.Unlock()
		return kept.rows, true
	}
	c.lists.mu.Unlock()
	prog, _, err := c.errand(ctx, cfg)
	if err != nil {
		return nil, false
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	var rows []provider.Facts
	cursor := ""
	for range 20 {
		var listed appserver.ModelList
		if err := prog.Call(asking, appserver.MethodModelList, appserver.ModelListParams{Cursor: cursor}, &listed); err != nil {
			return nil, false
		}
		for _, model := range listed.Data {
			if model.Model == "" {
				continue
			}
			row := provider.Facts{ID: model.Model, Title: model.DisplayName, Kind: "chat", Hidden: model.Hidden, Default: model.IsDefault,
				Rank: len(rows) + 1, APIs: []provider.APIMode{provider.ModeCodexAppServer}}
			for _, effort := range model.Efforts {
				if name := strings.ToLower(strings.TrimSpace(effort.Effort)); name != "" {
					row.Reasoning.Efforts = append(row.Reasoning.Efforts, name)
				}
			}
			if len(row.Reasoning.Efforts) > 0 {
				row.Reasoning.Known, row.Reasoning.Takes = true, true
			}
			rows = append(rows, row)
		}
		if listed.NextCursor == nil || *listed.NextCursor == "" {
			break
		}
		cursor = *listed.NextCursor
	}
	if len(rows) == 0 {
		return nil, false
	}
	c.lists.mu.Lock()
	if c.lists.held == nil {
		c.lists.held = map[string]offered{}
	}
	c.lists.held[cfg.Profile()] = offered{rows: rows, at: time.Now()}
	c.lists.mu.Unlock()
	return rows, true
}
