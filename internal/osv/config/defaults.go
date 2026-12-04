package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Malware check",
		About: "Checks packages for known malware before they run",
		Group: config.GroupSafety,
		Order: 20,
		Settings: []config.Setting{
			{Key: Endpoint, Title: "Service address", About: "OSV API URL for checking packages.",
				Default: "https://api.osv.dev/v1/query", Help: "Checks packages used by MCP servers through npx, uvx, or pipx, and packages installed by skills. Security audits also check for known vulnerabilities.",
				Env: []string{"OSV_ENDPOINT"}, Starts: []string{"https://", "http://"}, Advanced: true},
			{Key: CacheTTL, Title: "Cache duration", About: "How long to cache malware check results.",
				Default: time.Hour, Min: config.Bound(0), Env: []string{"OSV_CHECK_CACHE_TTL"}, Advanced: true},
		},
	}})
}
