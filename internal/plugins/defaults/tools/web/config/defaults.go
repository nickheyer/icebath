package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Web tools",
		About:  "Limits and caching of web searches and page reads",
		Order:  40,
		Into:   webconfig.Key,
		Settings: []config.Setting{
			{Key: CacheEnabled, Title: "Cache", About: "Reuse recent search results and pages instead of fetching them again.", Default: true},
			{Key: CacheExemptHosts, Title: "Fresh", About: "Sites whose pages are always fetched fresh.", Help: "A site covers its subdomains as well.",
				Default: []string{}, Entry: &config.Entry{Noun: "site"}, Advanced: true},
			{Key: ExtractCharLimit, Title: "Length", About: "The most text that is kept from one web page.",
				Help: "A longer page keeps its start and end, and the whole text is saved to a file.", Default: CharLimit, Counts: "characters",
				Least: config.Num(MinCharLimit), Most: config.Num(MaxCharLimit), Advanced: true},
			{Key: ExtractTimeout, Title: "Timeout", About: "How long one page read may take before it is given up.", Default: 2 * time.Minute,
				Zero: "No limit", Advanced: true},
			{Key: CacheTTLMinutes, Title: "Expiry", About: "How long a cached result is reused.", Default: 20 * time.Minute, Unit: time.Minute,
				Min: config.Bound(time.Minute), Max: config.Bound(24 * time.Hour), Advanced: true},
			{Key: Debug, Title: "Debug", About: "Record every web search and page read in a JSON file in the logs folder.", Default: false,
				Env: []string{"WEB_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
}
