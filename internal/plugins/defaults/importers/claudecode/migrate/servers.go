package migrate

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// A name as Claude Code writes it into the names of an MCP server's tools, every character but letters and digits an underscore
func toolPart(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, name)
}

// The server with the rules of Claude Code's settings that deny it applied: off when a rule denies it whole, the tools a rule denies left
// out
func (r *reading) denying(server migrate.Server) (migrate.Server, string) {
	prefix := "mcp__" + toolPart(server.Name)
	var tools []string
	for _, rule := range r.denied {
		rule = strings.TrimSpace(rule)
		switch {
		case strings.EqualFold(rule, prefix) || strings.EqualFold(rule, prefix+"__*"):
			server.Off = true
			return server, "Claude Code's settings denied it, so it comes off."
		case len(rule) > len(prefix)+2 && strings.EqualFold(rule[:len(prefix)+2], prefix+"__"):
			tool := rule[len(prefix)+2:]
			if !slices.Contains(server.Exclude, tool) {
				server.Exclude = append(server.Exclude, tool)
				tools = append(tools, tool)
			}
		}
	}
	if len(tools) > 0 {
		return server, "Claude Code's settings denied its tools " + strings.Join(tools, ", ") + ", which stay out."
	}
	return server, ""
}

// A thing of a server, the rules that deny it applied, under the key given or the one of its name, with what the person should know of it
func (r *reading) server(server migrate.Server, from, option, key, note string) {
	server, said := r.denying(server)
	thing := migrate.ServerThing(server, from, option)
	if key != "" {
		thing.Key = key
	}
	thing.Note = strings.TrimSpace(note + " " + said)
	r.add(thing)
}

// Your MCP servers, of its state and of its settings, the state's first; those of the projects it worked in, its own of each and those of
// each project's .mcp.json, those Claude Code was not told to start coming off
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
				"Claude Code started it in "+fsx.Tilde(project)+" alone; here every session of the profile has it.")
		}
		path := filepath.Join(project, ".mcp.json")
		file, err := migrate.ReadJSON(path)
		if err != nil {
			r.note(err.Error() + ", so the servers of that project stay out.")
			continue
		}
		enabled := append(migrate.Texts(settings["enabledMcpjsonServers"]), migrate.Texts(r.settings["enabledMcpjsonServers"])...)
		disabled := append(migrate.Texts(settings["disabledMcpjsonServers"]), migrate.Texts(r.settings["disabledMcpjsonServers"])...)
		for _, server := range migrate.ServersOf(migrate.Table(file, "mcpServers")) {
			if slices.Contains(disabled, server.Name) || !all && !slices.Contains(enabled, server.Name) {
				server.Off = true
			}
			r.server(server, fsx.Tilde(path)+", mcpServers."+server.Name, optProjects, "server/"+slug+"/"+migrate.Slug(server.Name, "server"),
				"The project "+fsx.Tilde(project)+" shares it; here every session of the profile has it.")
		}
	}
}

// Text with the folders of a plugin in place of the variables Claude Code puts them in: CLAUDE_PLUGIN_ROOT its own folder, and
// CLAUDE_PLUGIN_DATA the folder it keeps the plugin's data in, plugins/data/<id> of Claude Code's folder
func (r *reading) rooted(text string, plugin installed) string {
	data := filepath.Join(r.root, "plugins", "data", dataName(plugin.id))
	return strings.NewReplacer("${CLAUDE_PLUGIN_ROOT}", plugin.dir, "$CLAUDE_PLUGIN_ROOT", plugin.dir, "${CLAUDE_PLUGIN_DATA}", data,
		"$CLAUDE_PLUGIN_DATA", data).Replace(text)
}

// Name of the folder Claude Code keeps a plugin's data in: its id, each character but letters, digits, _ and - a dash
func dataName(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, id)
}

// The servers of a plugin as Claude Code loads them, each named for the plugin: those of its .mcp.json, then those its manifest gives in
// order, a file of servers or the servers themselves, a later one of a name in place of an earlier. A bundle, a program packed for Claude
// Code to unpack, is said and left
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
			r.note(err.Error() + ", so the servers of the plugin " + plugin.id + " it holds stay out.")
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
				r.left("The plugin " + plugin.id + " brings an MCP server packed as " + v + ", which Claude Code unpacks itself: add the " +
					"server on the MCP servers page once it is unpacked.")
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
		r.server(server, at, optPlugins, "", "It comes of the plugin "+plugin.id+".")
	}
}
