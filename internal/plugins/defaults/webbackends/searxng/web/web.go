package web

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	searxngconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/searxng/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

type backends struct{}

func Register(registry *web.Registry) {
	registry.Register(backends{})
}

func (backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:     "searxng",
		Title:    "SearXNG",
		About:    "Free search through a SearXNG server that you run",
		Settings: []string{searxngconfig.URL},
		Plans: []web.Plan{{
			Title:  "Self-hosted",
			Badge:  "free · self-hosted",
			About:  "Private search across many engines, on a server that you run",
			Key:    searxngconfig.URL,
			Prompt: "Your SearXNG server address, such as http://localhost:8080",
			Link:   "https://searx.space/",
		}},
		Search: search,
		Ready:  func(cfg *config.Config) bool { return base(cfg) != "" },
		Rank:   6,
	}}
}

// base returns the instance address without a trailing slash. It is empty when unset.
func base(cfg *config.Config) string {
	return strings.TrimRight(strings.TrimSpace(cfg.GetString(searxngconfig.URL)), "/")
}

type result struct {
	Title   web.Text `json:"title"`
	URL     web.Text `json:"url"`
	Content web.Text `json:"content"`
	Score   float64  `json:"score"`
}

// Searches the instance, rows ordered by descending score
func search(ctx context.Context, cfg *config.Config, query string, limit int) (*web.Results, error) {
	address, shown := web.Address(cfg, searxngconfig.URL, "")
	if address == "" {
		return web.Failed("SEARXNG_URL is not set"), nil
	}
	var answer struct {
		Results []result `json:"results"`
	}
	// The instance is shown in its written form, never with a reference's resolved address
	failure := web.GetJSON(ctx, cfg, "SearXNG", "SearXNG at "+shown, web.Request{
		URL:     address + "/search",
		Query:   url.Values{"q": {query}, "format": {"json"}, "pageno": {"1"}},
		Timeout: 15 * time.Second,
		Base:    address,
		Shown:   shown,
	}, &answer)
	if failure != nil {
		return failure, nil
	}
	rows := answer.Results
	slices.SortStableFunc(rows, func(a, b result) int { return cmp.Compare(b.Score, a.Score) })
	rows = rows[:min(max(limit, 0), len(rows))]
	hits := make([]web.Hit, len(rows))
	for i, row := range rows {
		hits[i] = web.Hit{Title: row.Title.String(), URL: row.URL.String(), Description: row.Content.String(), Position: i + 1}
	}
	return web.Found(hits), nil
}
