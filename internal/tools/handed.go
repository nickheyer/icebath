package tools

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// An exported MCP server configuration formatted for an external MCP runner.
type Handed struct {
	Name string
	// HTTP endpoint URL and headers (URL is empty for local stdio servers).
	URL     string
	Headers map[string]string
	// Executable, arguments, environment, and working directory for local stdio servers.
	Command string
	Args    []string
	Env     map[string]string
	Cwd     string
	Enabled bool
	// Call and startup timeouts (zero uses the runner's default).
	Timeout, Startup time.Duration
	// Exact tool allow/deny filters (nil means no filter, and an empty Include slice disables all tools).
	Include, Exclude []string
	// User-facing reason if icebath retains the server instead of exporting it. When non-empty, only Name, Enabled, and Kept are set.
	Kept string
	// User-facing notes for settings that have no counterpart in the target runner.
	Dropped []string
}

// Hander is implemented by registrants that export configured MCP servers for external runners.
type Hander interface {
	Hand(ctx context.Context, cfg *config.Config, cwd string) []Handed
}

// Hand collects resolved MCP servers from all Hander registrants for cfg and cwd, sorted stably by Name.
func (r *Registry) Hand(ctx context.Context, cfg *config.Config, cwd string) []Handed {
	var out []Handed
	for _, registrant := range r.registrants {
		if hander, ok := registrant.(Hander); ok {
			out = append(out, hander.Hand(ctx, cfg, cwd)...)
		}
	}
	slices.SortStableFunc(out, func(a, b Handed) int { return cmp.Compare(a.Name, b.Name) })
	return out
}
