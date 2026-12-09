package tools

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// One MCP server a registrant runs, as a program that runs MCP servers of its own would run it in icebath's place
type Handed struct {
	Name string
	// Address and headers of a server reached over HTTP, empty URL for one started on this computer
	URL     string
	Headers map[string]string
	// Program, arguments, environment and folder of a server started on this computer
	Command string
	Args    []string
	Env     map[string]string
	Cwd     string
	Enabled bool
	// Longest a tool call and the first connection may take, zero for the program's own
	Timeout, Startup time.Duration
	// Tools turned on or off by exact name, nil for no filter. An empty list of tools turned on turns every tool off
	Include, Exclude []string
	// Why icebath keeps running it, in the user's words, empty when another program can run it as set up. A server icebath keeps says
	// nothing more than its name, whether it is on and this
	Kept string
	// Settings of it the other program has no counterpart for, each in the user's words
	Dropped []string
}

// Registrant whose tools are those of MCP servers it runs: each server the settings set up, as a program that runs MCP servers of its own
// takes it over, resolved and checked as the registrant would start it
type Hander interface {
	Hand(ctx context.Context, cfg *config.Config, cwd string) []Handed
}

// Every server the registrants that run MCP servers hand over for the session of the settings, which works in the folder, sorted by name,
// servers of one name in the order their registrants were registered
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
