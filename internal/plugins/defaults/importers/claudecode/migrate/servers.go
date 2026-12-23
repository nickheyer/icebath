package migrate

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// toolPart normalizes an MCP server name to Claude Code's tool-name segment format.
func toolPart(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, name)
}

// denying applies Claude Code server and tool denial rules to server and returns an explanatory note.
func (r *reading) denying(server migrate.Server) (migrate.Server, string) {
	prefix := "mcp__" + toolPart(server.Name)
	var tools []string
	for _, rule := range r.denied {
		rule = strings.TrimSpace(rule)
		switch {
		case strings.EqualFold(rule, prefix) || strings.EqualFold(rule, prefix+"__*"):
			server.Off = true
			return server, "Disabled in Claude Code settings; importing as disabled."
		case len(rule) > len(prefix)+2 && strings.EqualFold(rule[:len(prefix)+2], prefix+"__"):
			tool := rule[len(prefix)+2:]
			if !slices.Contains(server.Exclude, tool) {
				server.Exclude = append(server.Exclude, tool)
				tools = append(tools, tool)
			}
		}
	}
	if len(tools) > 0 {
		return server, "Excluded tools denied in Claude Code settings: " + strings.Join(tools, ", ") + "."
	}
	return server, ""
}

// server registers an MCP server migration item after applying denial rules and optional key/note overrides.
func (r *reading) server(server migrate.Server, from, option, key, note string) {
	server, said := r.denying(server)
	thing := migrate.ServerThing(server, from, option)
	if key != "" {
		thing.Key = key
	}
	thing.Note = strings.TrimSpace(note + " " + said)
	r.add(thing)
}

// servers imports global and per-project MCP servers from state and settings files.
func (r *reading) servers() {
	seen := map[string]bool{}
	for _, source := range []struct {
		table map[string]any
		from  string
	}{{migrate.Table(r.state, "mcpServers"), fsx.Tilde(r.statePath) + ", mcpServers."}, {migrate.Table(r.settings, "mcpServers"),
		fsx.Tilde(r.settingsPath) + ", mcpServers."}} {
		for _, server := range migrate.ServersOf(source.table) {
			if !seen[server.Name] {
				seen[server.Name] = true
				r.server(server, source.from+server.Name, optServers, "", "")
			}
		}
	}
	projects := migrate.Table(r.state, "projects")
	all := migrate.Truth(r.settings["enableAllProjectMcpServers"])
	for _, project := range slices.Sorted(maps.Keys(projects)) {
		settings, _ := projects[project].(map[string]any)
		slug := migrate.Slug(filepath.Base(project), "project")
		for _, server := range migrate.ServersOf(migrate.Table(settings, "mcpServers")) {
			r.server(server, fsx.Tilde(r.statePath)+", projects."+project+".mcpServers."+server.Name, optProjects,
				"server/"+slug+"/"+migrate.Slug(server.Name, "server"),
				"Scoped to "+fsx.Tilde(project)+" in Claude Code; available across all profile sessions in icebath.")
		}
		path := filepath.Join(project, ".mcp.json")
		file, err := migrate.ReadJSON(path)
		if err != nil {
			r.note(err.Error() + "; skipping project MCP servers.")
			continue
		}
		enabled := append(migrate.Texts(settings["enabledMcpjsonServers"]), migrate.Texts(r.settings["enabledMcpjsonServers"])...)
		disabled := append(migrate.Texts(settings["disabledMcpjsonServers"]), migrate.Texts(r.settings["disabledMcpjsonServers"])...)
		for _, server := range migrate.ServersOf(migrate.Table(file, "mcpServers")) {
			if slices.Contains(disabled, server.Name) || !all && !slices.Contains(enabled, server.Name) {
				server.Off = true
			}
			r.server(server, fsx.Tilde(path)+", mcpServers."+server.Name, optProjects, "server/"+slug+"/"+migrate.Slug(server.Name, "server"),
				"Shared by project "+fsx.Tilde(project)+"; available across all profile sessions in icebath.")
		}
	}
}

// rooted substitutes CLAUDE_PLUGIN_ROOT and CLAUDE_PLUGIN_DATA placeholders in text.
func (r *reading) rooted(text string, plugin installed) string {
	data := filepath.Join(r.root, "plugins", "data", dataName(plugin.id))
	return strings.NewReplacer("${CLAUDE_PLUGIN_ROOT}", plugin.dir, "$CLAUDE_PLUGIN_ROOT", plugin.dir, "${CLAUDE_PLUGIN_DATA}", data,
		"$CLAUDE_PLUGIN_DATA", data).Replace(text)
}

// dataName sanitizes a plugin ID into the directory name used under plugins/data.
func dataName(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, id)
}

// pluginServers imports MCP servers declared in a plugin .mcp.json and manifest, noting packed bundles that must be unpacked manually.
func (r *reading) pluginServers(plugin installed, manifest map[string]any, from string) {
	type found struct {
		server migrate.Server
		from   string
	}
	var names []string
	byName := map[string]found{}
	take := func(table map[string]any, from string) {
		if inner := migrate.Table(table, "mcpServers"); inner != nil {
			table = inner
		}
		for _, server := range migrate.ServersOf(table) {
			if _, ok := byName[server.Name]; !ok {
				names = append(names, server.Name)
			}
			byName[server.Name] = found{server: server, from: from + ", " + server.Name}
		}
	}
	read := func(path string) {
		if file, err := migrate.ReadJSON(path); err != nil {
			r.note(err.Error() + "; skipping MCP servers for plugin " + plugin.id + ".")
		} else if file != nil {
			take(file, fsx.Tilde(path))
		}
	}
	read(filepath.Join(plugin.dir, ".mcp.json"))
	for _, item := range listed(manifest["mcpServers"]) {
		switch v := item.(type) {
		case map[string]any:
			take(v, from+", mcpServers")
		case string:
			if ending := strings.ToLower(path.Ext(v)); ending == ".mcpb" || ending == ".dxt" {
				r.left("Plugin " + plugin.id + " includes a packed MCP bundle (" + v + "). Unpack it and add the server with /mcp add <name> <command>.")
			} else if at := inside(plugin.dir, v); at != "" {
				read(at)
			}
		}
	}
	for _, name := range names {
		server, at := byName[name].server, byName[name].from
		server.Name = plugin.name + "-" + server.Name
		server.Command, server.URL, server.Cwd = r.rooted(server.Command, plugin), r.rooted(server.URL, plugin), r.rooted(server.Cwd, plugin)
		for i, arg := range server.Args {
			server.Args[i] = r.rooted(arg, plugin)
		}
		for variable, value := range server.Env {
			server.Env[variable] = r.rooted(value, plugin)
		}
		r.server(server, at, optPlugins, "", "Provided by plugin "+plugin.id+".")
	}
}
