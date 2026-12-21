package tools

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Manage is the tool name for connecting and authorizing MCP servers.
const Manage = "manage_connections"

// Register registers MCP server tools, manage_connections, dynamic server config sections, and config write guards.
func Register(registry *tools.Registry, profiles *profile.Registry, cfg *config.Config, catalog *mcp.Registry, helpers Helpers, owner mcp.Owner) *Manager {
	m := newManager(cfg, catalog, helpers, owner)
	m.tools = registry
	registry.Register(m)
	profiles.Register(m)
	cfg.Register(sections{m: m})
	guard(cfg, m)
	return m
}

// Tools returns manage_connections followed by all profile and lent server tool definitions.
func (m *Manager) Tools() []tools.Def {
	defs := []tools.Def{m.manageDef()}
	m.mu.Lock()
	pools := make([]*pool, 0, len(m.pools)+len(m.lent))
	for _, p := range m.pools {
		pools = append(pools, p)
	}
	// Profile tools precede lent tools so profile entries win on name collisions.
	for _, key := range slices.Sorted(maps.Keys(m.lent)) {
		pools = append(pools, m.lent[key])
	}
	m.mu.Unlock()
	for _, p := range pools {
		defs = append(defs, p.definitions()...)
	}
	return defs
}

// Prepare starts connecting profile and lent servers and waits up to the configured discovery timeout.
func (m *Manager) Prepare(env *tools.Env) {
	if env == nil || env.Config == nil || safe(env.Config) {
		return
	}
	p := m.pool(env.Config)
	p.ask(tools.ConsentOf(env))
	run := p.discover(env.Cwd)
	// Also start any lent servers attached to the session.
	lent := run
	if held := m.lentTo(env.Config, env.Cwd); held != nil {
		held.ask(tools.ConsentOf(env))
		lent = held.discover(env.Cwd)
	}
	key := mcpconfig.DiscoveryTimeout
	if env.OneShot {
		key = mcpconfig.SingleQueryTimeout
	}
	t := time.NewTimer(env.Config.GetDuration(key))
	defer t.Stop()
	for _, pass := range []*discovery{run, lent} {
		select {
		case <-pass.done:
		case <-t.C:
			return
		}
	}
}

// safe reports whether safe mode disables all MCP servers for cfg.
func safe(cfg *config.Config) bool {
	return cfg.GetBool(launchconfig.SafeMode)
}

// Start begins asynchronous MCP server discovery for cfg's profile.
func (m *Manager) Start(cfg *config.Config) {
	m.pool(cfg).discover("")
}

// Exposed lists read/browser/utility tools safe to expose via `mcp serve --tools` without granting shell, filesystem, or delegation access.
var Exposed = []string{"web_search", "web_extract", "browser_navigate", "browser_click", "browser_type", "browser_press", "browser_snapshot",
	"browser_scroll", "browser_back", "browser_get_images", "browser_console", "browser_vision", "vision_analyze", "image_generate",
	"image_upscale", "skill_view", "skills_list", "text_to_speech"}

func (m *Manager) manageDef() tools.Def {
	return tools.Def{
		Name:     Manage,
		Toolset:  "connections",
		Title:    "Connect",
		About:    "Add MCP servers, turn them on and sign in to them",
		Group:    "MCP servers",
		Icon:     tools.IconServer,
		ViewKind: tools.ViewConnections,
		// A background fork cannot show the user a card or a sign-in link, so the tool stays out of its list.
		Unforked: true,
		Schema: map[string]any{
			"description": "Connect the user to MCP servers: a server from the bundled catalog or one already in the user's MCP server settings, each with " +
				"its own credentials and OAuth. 'status' lists the configured servers, whether each is connected, and the catalog entries not yet " +
				"installed. 'display' shows the user a browsable card of servers and waits for Continue; put names to suggest in 'connectors'. It " +
				"returns connected and newly_connected (plus timed_out), and the user saw the list, so do not repeat it. Where no card exists it returns " +
				"status. 'install' adds a catalog entry, 'enable' re-enables a disabled configured server, 'authorize' runs its OAuth. " +
				"Pass SEVERAL names in one call. Where a client watches the session the call shows the user a connection card, with what each server will " +
				"run or contact, and blocks until every server is connected, skipped, or the deadline passes. Where no card exists (a one-shot run, a " +
				"scheduled job, a messaging chat) each target runs at once and the result reports what happened, with a link for the USER to open in a " +
				"browser when one is needed (never open it yourself). Never hand-edit the MCP server settings. Always use this tool. After a skip or a " +
				"timeout, do not re-ask on your own: continue without the server or ask in chat. A later request from the USER for that same server is " +
				"not a re-ask, so run it. A connected server's tools are named in the result and are callable on your next step. This tool can NOT " +
				"remove a server or revoke its authorization. Only the USER can do that, so direct the user to /mcp.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []any{"status", "display", "install", "enable", "authorize"}, "default": "status",
						"description": "install takes catalog entry names, enable and authorize take configured server names, and status and display " +
							"take optional names."},
					"connectors": map[string]any{
						"type": "array",
						"items": map[string]any{"anyOf": []any{
							map[string]any{"type": "string"},
							map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []any{"name"},
								"additionalProperties": false},
						}},
						"description": "The MCP server names, e.g. [\"linear\", \"deepwiki\"]. Required for install, enable and authorize; a filter " +
							"for status; suggestions for display.",
					},
				},
				"required": []string{},
			},
		},
		Handler: func(ctx context.Context, call *tools.Call) string { return m.manage(ctx, call) },
		// Safe mode disables all MCP connections.
		Check: func(env *tools.Env) bool { return env == nil || env.Config == nil || !safe(env.Config) },
		Lacks: func(*tools.Env) string { return "icebath was started in safe mode, which disables MCP servers." },
		// Connection operations manage their own user-facing timeout.
		Timeout: -1,
		Search:  tools.Listed,
		// Keep full manage_connections results in previews so connection cards retain target state.
		Preview: tools.Preview{Whole: true},
	}
}

// Groups returns the MCP settings tool group and per-server tool groups for each active pool.
func (m *Manager) Groups() []tools.Group {
	groups := []tools.Group{{
		Title: "MCP servers",
		Order: 80,
		Link: &tools.GroupLink{
			ConfigSection: mcpconfig.Key,
			Label:         "MCP servers",
			Guidance:      "Manage MCP servers in /mcp.",
			SlashCommand:  "mcp",
		},
	}}
	m.mu.Lock()
	pools := make([]*pool, 0, len(m.pools))
	for _, p := range m.pools {
		pools = append(pools, p)
	}
	m.mu.Unlock()
	for _, p := range pools {
		p.mu.Lock()
		for name := range p.servers {
			display := cmp.Or(shownLine(name), strconv.Quote(name))
			groups = append(groups, tools.Group{
				Title:        name,
				Profile:      p.profile,
				Management:   tools.ManageExternal,
				ManagedState: "Server-managed",
				ManagedNote:  "Tools from " + display + " are managed on its MCP server settings page.",
				Link: &tools.GroupLink{
					ConfigSection: mcpconfig.Key,
					ResourceID:    name,
					Label:         "Manage " + display,
					Guidance:      "Open MCP server " + display + " (/mcp " + display + ").",
					// The command takes the server's own name, which the cleaned display text may differ from.
					SlashCommand: "mcp " + name,
				},
			})
		}
		p.mu.Unlock()
	}
	return groups
}
