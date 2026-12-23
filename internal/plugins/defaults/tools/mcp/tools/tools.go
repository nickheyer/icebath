package tools

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Manage is the tool name for connecting and authorizing MCP servers.
const Manage = "manage_connections"

// Register registers MCP server tools, manage_connections, dynamic server config sections, and config write guards.
func Register(registry *tools.Registry, profiles *profile.Registry, cfg *config.Config, catalog *mcp.Registry, helpers Helpers, owner mcp.Owner) *Servers {
	m := newServers(cfg, catalog, helpers, owner)
	m.tools = registry
	registry.Register(m)
	profiles.Register(m)
	cfg.Register(sections{m: m})
	guard(cfg, m)
	return m
}

// SavedFolders names the profile folder the media an MCP server returns is saved in (content.go, save), whose files a result's content
// blocks point to and ToolService.Saved reads.
func (m *Servers) SavedFolders() []string { return []string{"cache/mcp"} }

// Tools returns manage_connections followed by all profile and lent server tool definitions.
func (m *Servers) Tools() []tools.Def {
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
func (m *Servers) Prepare(env *tools.Env) {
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
func (m *Servers) Start(cfg *config.Config) {
	m.pool(cfg).discover("")
}

// Exposed lists the agent's tools that are safe to serve over MCP (McpService.ServeTools, McpService.CallTool and the endpoint at
// /v1/mcp), for they grant no shell, file or delegation access.
var Exposed = []string{"web_search", "web_extract", "browser_navigate", "browser_click", "browser_type", "browser_press", "browser_snapshot",
	"browser_scroll", "browser_back", "browser_get_images", "browser_console", "browser_vision", "vision_analyze", "image_generate",
	"image_upscale", "skill_view", "skills_list", "text_to_speech"}

func (m *Servers) manageDef() tools.Def {
	return tools.Def{
		Name:     Manage,
		Toolset:  "connections",
		Title:    "Connect",
		About:    "Add MCP servers, turn them on and sign in to them",
		Group:    "MCP servers",
		Icon:     tools.IconServer,
		ViewKind: tools.ViewConnections,
		// A background fork cannot ask the user anything or show a sign-in link, so the tool stays out of its list.
		Unforked: true,
		Schema: map[string]any{
			"description": "Connect the user to MCP servers: a server from the bundled catalog or one already in the user's MCP server settings, each with " +
				"its own credentials and OAuth. 'status' lists the configured servers, whether each is connected, and the catalog entries not yet " +
				"installed. 'display' offers the user the servers to browse and waits for them to continue; put names to suggest in 'connectors'. It " +
				"returns connected and newly_connected (plus timed_out), and the user saw the list, so do not repeat it. Where no client can ask the user it returns " +
				"status. 'install' adds a catalog entry, 'enable' re-enables a disabled configured server, 'authorize' runs its OAuth. " +
				"Pass SEVERAL names in one call. Where a client watches the session the call asks the user in a connection prompt, with what each server will " +
				"run or contact, and blocks until every server is connected, skipped, or the deadline passes. Where no client can ask the user (a single run, a " +
				"scheduled job, a messaging chat) each target runs at once and the result reports what happened, with a link for the USER to open in a " +
				"browser when one is needed (never open it yourself). Never hand-edit the MCP server settings. Always use this tool. After a skip or a " +
				"timeout, do not re-ask on your own: continue without the server or ask in chat. A later request from the USER for that same server is " +
				"not a re-ask, so run it. A connected server's tools are named in the result and are callable on your next step. This tool can NOT " +
				"remove a server or revoke its authorization. Only the USER can do that, so direct the user to /mcp remove <server> or /mcp " +
				"sign-out <server>.",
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
		Returns: connectionsReturns(),
		// Safe mode disables all MCP connections.
		Check: func(env *tools.Env) bool { return env == nil || env.Config == nil || !safe(env.Config) },
		Lacks: func(*tools.Env) string { return "icebath was started in safe mode, which disables MCP servers." },
		// Connection operations manage their own user-facing timeout.
		Timeout: -1,
		Search:  tools.Listed,
		// Keep full manage_connections results in previews so a client showing them keeps every target's state.
		Preview: tools.Preview{Whole: true},
	}
}

// connectionsReturns is the shape of a manage_connections result: the status of the servers, what showing the servers to the person
// did, or the state of an operation that connects targets (connections.Operation.Result).
func connectionsReturns() map[string]any {
	titles := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	row := tools.Returned("", []string{"name", "state", "shown", "connected", "enabled", "transport", "tools"}, map[string]any{
		"name":      tools.Property("string", "Name of the server."),
		"state":     tools.Property("string", "connected, configured, connecting, failed, lazy, disabled or recycled."),
		"shown":     tools.Property("string", "The state in words."),
		"connected": tools.Property("boolean", "True when its tools can be called."),
		"enabled":   tools.Property("boolean", "True when the server is turned on."),
		"transport": tools.Property("string", "How icebath reaches the server."),
		"tools":     tools.Property("integer", "Number of its tools."),
		"signed_in": tools.Property("boolean", "True when its OAuth sign-in is in place."),
		"missing":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Variables its settings name that are not set."},
		"error":     tools.Property("string", "Why it failed."),
	})
	variable := tools.Returned("", []string{"name", "prompt", "required", "secret"}, map[string]any{
		"name":     tools.Property("string", "Name of the variable."),
		"prompt":   tools.Property("string", "What to ask the person for."),
		"required": tools.Property("boolean", "True when the server cannot start without it."),
		"secret":   tools.Property("boolean", "True when its value is a secret."),
	})
	target := tools.Returned("", []string{"name", "kind", "action", "state"}, map[string]any{
		"name":            tools.Property("string", "Name of the server."),
		"kind":            tools.Property("string", "Kind of target."),
		"action":          tools.Property("string", "install, enable or authorize."),
		"state":           tools.Property("string", "State of the target in the operation."),
		"phase":           tools.Property("string", "Step a target that is under way is at."),
		"detail":          tools.Property("string", "Words about the target's state."),
		"instructions":    tools.Property("string", "What the person has to do, while the operation is open."),
		"connect_url":     tools.Property("string", "Address the person opens to sign in."),
		"required_env":    map[string]any{"type": "array", "items": variable, "description": "Variables the server asks for."},
		"tools":           titles,
		"tools_listing":   tools.Property("string", "The tools of the connected server, in words."),
		"discovery_error": tools.Property("string", "Why listing its tools failed."),
	})
	return tools.Returned("", nil, map[string]any{
		"status":          tools.Property("string", "ok for the status of the servers, settled or initiated for an operation."),
		"note":            tools.Property("string", "What happens next."),
		"servers":         map[string]any{"type": "array", "items": row, "description": "The servers configured in the profile."},
		"catalog":         titles,
		"connected":       titles,
		"newly_connected": titles,
		"suggested":       titles,
		"said":            tools.Property("string", "What the person wrote when they closed the list of servers."),
		"timed_out":       tools.Property("boolean", "True when the person did not answer in time."),
		"op_id":           tools.Property("string", "ID of the connection operation."),
		"seq":             tools.Property("integer", "Sequence number of the operation's last change."),
		"deadline_at":     tools.Property("number", "When the operation stops waiting, in seconds since 1970."),
		"settled_at":      tools.Property("number", "When the operation settled, in seconds since 1970."),
		"settled_by":      tools.Property("string", "What settled it."),
		"targets":         map[string]any{"type": "array", "items": target, "description": "Each server the operation acts on."},
		"error":           tools.Property("string", "Why the call was refused."),
	})
}

// Groups returns the MCP settings tool group and per-server tool groups for each active pool.
func (m *Servers) Groups() []tools.Group {
	groups := []tools.Group{{
		Title: "MCP servers",
		Order: 80,
		Link: &tools.GroupLink{
			ConfigSection: mcpconfig.Key,
			Label:         "MCP servers",
			Guidance:      "List, add and change MCP servers with /mcp.",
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
				ManagedNote:  "Tools from " + display + " are managed with /mcp tools " + display + ".",
				Link: &tools.GroupLink{
					ConfigSection: mcpconfig.Key,
					ResourceID:    name,
					Label:         "Manage " + display,
					Guidance:      "Choose the tools of MCP server " + display + " with /mcp tools " + display + ".",
					// The command takes the server's own name, which the cleaned display text may differ from.
					SlashCommand: "mcp tools " + name,
				},
			})
		}
		p.mu.Unlock()
	}
	return groups
}
