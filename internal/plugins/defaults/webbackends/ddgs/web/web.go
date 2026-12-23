package web

import (
	"context"
	"fmt"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ddgsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/ddgs/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// timeout is the maximum duration for a complete search.
const timeout = 30 * time.Second

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     "ddgs",
		Title:    "DuckDuckGo",
		About:    "Free keyless search across multiple search engines",
		Settings: []string{ddgsconfig.Region, ddgsconfig.SafeSearch, ddgsconfig.TimeLimit, ddgsconfig.Proxy},
		Plans: []web.Plan{{
			Title: "Free, no key",
			Badge: "free · no key · search only",
			About: "Search only; pair DuckDuckGo with a page extraction provider",
		}},
		Search: search,
		// Disabled until selected via web backend settings.
		Ready: func(cfg *config.Config) bool { return web.Picked(cfg, "ddgs") },
		Rank:  8,
	}}
}

// search runs lookup within timeout and maps failures to web.Results.
func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	capped, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hits, err := lookup(capped, cfg, query, max(1, limit))
	switch {
	case err == nil:
		return web.Found(hits), nil
	case ctx.Err() != nil:
		return web.Failed("DuckDuckGo search interrupted"), nil
	case capped.Err() != nil:
		return web.Failed(fmt.Sprintf("DuckDuckGo search timed out after %s because DuckDuckGo may be rate-limiting or slow. Try again later or switch to a different search provider.", timeout)), nil
	}
	return web.Failed("DuckDuckGo search failed: " + err.Error()), nil
}
