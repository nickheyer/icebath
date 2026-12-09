package transport

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long the models Codex offered are trusted before Codex is asked again
const modelsKept = 10 * time.Minute

// The models Codex offered a profile, with when they were read
type offered struct {
	rows []provider.Facts
	at   time.Time
}

// Models Codex offered each profile, by profile
type modelLists struct {
	mu   sync.Mutex
	held map[string]offered
}

// The Codex app answers for the routes of its own request format before the kinds of their providers
func (c *Codex) Format() provider.APIMode {
	return provider.ModeCodexAppServer
}

// Kinds returns nil: the Codex app lists for the routes of its own request format, whatever the kind of their provider
func (c *Codex) Kinds() []string {
	return nil
}

// List returns the models Codex offers a provider on the Codex app with Codex's own sign-in, as its account reaches them whatever the
// provider lists, in Codex's order: each with its name, whether Codex hides it or starts with it, and the efforts it takes. false for a
// route Codex reaches with the provider's account, whose kind lists them, and when Codex can't be asked.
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
