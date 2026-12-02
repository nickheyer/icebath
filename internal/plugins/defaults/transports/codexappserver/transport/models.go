package transport

import (
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long the models Codex offered are trusted before Codex is asked again
const modelsKept = 10 * time.Minute

// The models Codex offered a profile, with when they were read
type offered struct {
	ids []string
	at  time.Time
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

// The models Codex offers a provider on the Codex app with Codex's own sign-in, as its account reaches them whatever the provider lists;
// false for a route Codex reaches with the provider's account, whose kind lists them, and when Codex can't be asked
func (c *Codex) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Mode != provider.ModeCodexAppServer || cfg.GetString(codexappconfig.SignIn) != codexappconfig.ByCodex {
		return nil, false
	}
	c.lists.mu.Lock()
	if kept, ok := c.lists.held[cfg.Profile()]; ok && time.Since(kept.at) < modelsKept {
		c.lists.mu.Unlock()
		return kept.ids, true
	}
	c.lists.mu.Unlock()
	prog, _, err := c.errand(ctx, cfg)
	if err != nil {
		return nil, false
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	var ids []string
	cursor := ""
	for range 20 {
		var listed appserver.ModelList
		if err := prog.Call(asking, appserver.MethodModelList, appserver.ModelListParams{Cursor: cursor}, &listed); err != nil {
			return nil, false
		}
		for _, model := range listed.Data {
			if !model.Hidden && model.Model != "" {
				ids = append(ids, model.Model)
			}
		}
		if listed.NextCursor == nil || *listed.NextCursor == "" {
			break
		}
		cursor = *listed.NextCursor
	}
	if len(ids) == 0 {
		return nil, false
	}
	c.lists.mu.Lock()
	if c.lists.held == nil {
		c.lists.held = map[string]offered{}
	}
	c.lists.held[cfg.Profile()] = offered{ids: ids, at: time.Now()}
	c.lists.mu.Unlock()
	return ids, true
}
