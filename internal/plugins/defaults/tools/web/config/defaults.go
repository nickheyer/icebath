package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Web tools",
		About:  "Limits and caching for web tools",
		Order:  40,
		Into:   webconfig.Key,
		Settings: []config.Setting{
			{Key: CacheEnabled, Title: "Cache", About: "Reuse recent search results and pages instead of fetching them again.", Default: true},
			{Key: CacheExemptHosts, Title: "Uncached sites", About: "Sites to always fetch without using the cache.", Help: "Includes subdomains.",
				Default: []string{}, Entry: &config.Entry{Noun: "site"}, Advanced: true},
			{Key: ExtractCharLimit, Title: "Page length", About: "Maximum characters returned from a web page.",
				Help: "Longer pages return the start and end, with the full text saved to a file.", Default: CharLimit, Counts: "characters",
				Least: config.Num(MinCharLimit), Most: config.Num(MaxCharLimit), Advanced: true},
			{Key: ExtractTimeout, Title: "Timeout", About: "Maximum time to fetch a page.", Default: 2 * time.Minute,
				Empty: true, Advanced: true},
			{Key: CacheTTLMinutes, Title: "Cache duration", About: "How long to reuse cached results.", Default: 20 * time.Minute, Unit: time.Minute,
				Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour), Advanced: true},
			{Key: Debug, Title: "Debug", About: "Save search and page requests as JSON in the logs folder.", Default: false,
				Env: []string{"WEB_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
}
