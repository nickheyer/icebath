package migrate

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// markdown returns sorted markdown file paths beneath dir at any depth.
func markdown(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(strings.ToLower(path), ".md") {
			out = append(out, path)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// form configures how a Claude Code markdown artifact is converted into an icebath skill.
type form struct {
	option, noun string
	// Intro template formatted with the item name before the markdown body.
	lead string
}

var (
	commandForm = form{optCommands, "Command", "Run the instructions for Claude Code slash command /%s. " +
		"Treat user input as $ARGUMENTS and positional words as $1, $2, and so on."}
	agentForm = form{optAgents, "Subagent", "Follow the instructions for the Claude Code %s subagent below for the current task."}
	styleForm = form{optOutputStyles, "Output style", "Respond using the Claude Code %s output style below when requested by the task."}
)

// skillOf imports a Claude Code markdown file as an icebath skill.
func (r *reading) skillOf(path, name, described, from string, kind form, plugin string) {
	text, err := migrate.ReadText(path)
	if err != nil {
		r.note("Could not read " + fsx.Tilde(path) + "; skipping.")
		return
	}
	r.skillText(text, name, described, from, kind, plugin)
}

// skillText parses markdown text into a skill entry under kind and adds it to the migration plan.
func (r *reading) skillText(text, name, described, from string, kind form, plugin string) {
	fields, body := migrate.Frontmatter(text)
	if strings.TrimSpace(body) == "" {
		return
	}
	description := cmp.Or(strings.TrimSpace(described), migrate.Text(fields["description"]))
	if description == "" {
		description = strs.Line(body)
	}
	slug := migrate.Slug(name, "skill")
	if plugin != "" {
		slug = migrate.Slug(plugin+"-"+name, "skill")
	}
	lead := strings.ReplaceAll(kind.lead, "%s", name)
	files := map[string]string{"SKILL.md": migrate.SkillText(slug, kind.noun+" "+name, description, "# "+kind.noun+" "+name+"\n\n"+lead+
		"\n\n"+strings.TrimSpace(body))}
	thing := migrate.Thing{Key: "skill/" + slug, Title: kind.noun + " " + name, From: from, Option: kind.option,
		Value: migrate.Skill{Name: slug, Description: description, Files: files, Category: category}, Digest: migrate.FilesDigest(files)}
	if plugin != "" {
		thing.Option, thing.Title = optPlugins, thing.Title+" from plugin "+plugin
	}
	if len(migrate.Texts(fields["allowed-tools"]))+len(migrate.Texts(fields["tools"])) > 0 {
		thing.Note = "Claude Code restricted this entry to specific tools; in icebath it can access all available tools."
	}
	r.add(thing)
}

// named derives a skill name from path relative to dir by replacing path separators with hyphens.
func named(dir, path string) string {
	rel, _ := filepath.Rel(dir, path)
	rel = strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
	return strings.ReplaceAll(rel, "/", "-")
}

// skillFolders registers every skill directory containing SKILL.md under root.
func (r *reading) skillFolders(root, option, plugin string) {
	for _, dir := range migrate.SkillFolders(root, false) {
		r.skillFolder(dir, filepath.Base(dir), option, plugin)
	}
}

// skillFolder adds a single skill directory entry, prefixing plugin names when distinct from name.
func (r *reading) skillFolder(dir, name, option, plugin string) {
	slug := migrate.Slug(name, "skill")
	title := "Skill " + name
	if plugin != "" {
		if name != plugin {
			slug = migrate.Slug(plugin+"-"+name, "skill")
		}
		title += " from plugin " + plugin
	}
	r.add(migrate.Thing{Key: "skill/" + slug, Title: title, From: fsx.Tilde(dir), Option: option,
		Value: migrate.Skill{Name: slug, Folder: dir, Category: category}, Digest: migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__",
			".venv")})
}

// skills imports user skills, slash commands, subagents, and output styles.
func (r *reading) skills() {
	r.skillFolders(filepath.Join(r.root, "skills"), optSkills, "")
	for _, set := range []struct {
		dir  string
		kind form
	}{{"commands", commandForm}, {"agents", agentForm}, {"output-styles", styleForm}} {
		dir := filepath.Join(r.root, set.dir)
		for _, path := range markdown(dir) {
			r.skillOf(path, named(dir, path), "", fsx.Tilde(path), set.kind, "")
		}
	}
}

// listed normalizes a manifest field that may be nil, a single item, or a slice into a slice.
func listed(value any) []any {
	switch v := value.(type) {
	case nil:
		return nil
	case []any:
		return v
	}
	return []any{value}
}

// inside resolves rel within root, returning "" if empty or escaping root.
func inside(root, rel string) string {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return ""
	}
	path := filepath.Join(root, filepath.FromSlash(rel))
	if !fsx.Inside(path, root) {
		return ""
	}
	return path
}

// installed describes an installed Claude Code plugin.
type installed struct {
	id, name, dir string
}

// installed returns installed plugins partitioned into enabled and disabled lists.
func (r *reading) installed() (on, off []installed) {
	path := filepath.Join(r.root, "plugins", "installed_plugins.json")
	list, err := migrate.ReadJSON(path)
	if err != nil {
		r.note(err.Error() + "; skipping plugins.")
		return nil, nil
	}
	enabled := migrate.Table(r.settings, "enabledPlugins")
	for _, id := range slices.Sorted(maps.Keys(migrate.Table(list, "plugins"))) {
		raw := migrate.Table(list, "plugins")[id]
		var dir string
		switch entry := raw.(type) {
		case map[string]any:
			dir = migrate.Text(entry["installPath"])
		case []any:
			// V2 format stores a list of scope entries; prefer user scope.
			for _, item := range entry {
				install, _ := item.(map[string]any)
				if path := migrate.Text(install["installPath"]); path != "" && (dir == "" || migrate.Text(install["scope"]) == "user") {
					dir = path
				}
			}
		}
		if dir == "" || !fsx.IsDir(dir) {
			continue
		}
		name, _, _ := strings.Cut(id, "@")
		plugin := installed{id: id, name: name, dir: dir}
		if migrate.Truth(enabled[id]) {
			on = append(on, plugin)
		} else {
			off = append(off, plugin)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(enabled)) {
		if migrate.Truth(enabled[id]) && !slices.ContainsFunc(on, func(p installed) bool { return p.id == id }) {
			r.left("Plugin " + id + " is enabled in settings but not installed; skipping.")
		}
	}
	return on, off
}

// plugins imports skills, commands, subagents, output styles, hooks, and MCP servers from enabled plugins.
func (r *reading) plugins() {
	on, off := r.installed()
	for _, plugin := range on {
		path := filepath.Join(plugin.dir, ".claude-plugin", "plugin.json")
		manifest, err := migrate.ReadJSON(path)
		if err != nil {
			r.note(err.Error() + "; loading plugin " + plugin.id + " from standard directories only.")
		}
		from := fsx.Tilde(path)
		r.pluginSkills(plugin, manifest)
		for _, set := range []struct {
			key, dir string
			kind     form
		}{{"commands", "commands", commandForm}, {"agents", "agents", agentForm}, {"outputStyles", "output-styles", styleForm}} {
			r.pluginFiles(plugin, manifest, from, set.key, set.dir, set.kind)
		}
		r.pluginHooks(plugin, manifest, from)
		r.pluginServers(plugin, manifest, from)
	}
	if len(off) > 0 {
		var ids []string
		for _, plugin := range off {
			ids = append(ids, plugin.id)
		}
		r.note("Skipping disabled Claude Code plugins: " + strings.Join(ids, ", ") + ".")
	}
}

// pluginSkills loads skills from a plugin skills directory and manifest declarations.
func (r *reading) pluginSkills(plugin installed, manifest map[string]any) {
	folder := filepath.Join(plugin.dir, "skills")
	declared := listed(manifest["skills"])
	if len(declared) == 0 && !fsx.IsDir(folder) && fsx.IsFile(filepath.Join(plugin.dir, "SKILL.md")) {
		r.skillFolder(plugin.dir, plugin.name, optPlugins, plugin.name)
		return
	}
	r.skillFolders(folder, optPlugins, plugin.name)
	for _, item := range declared {
		rel, _ := item.(string)
		dir := inside(plugin.dir, rel)
		switch {
		case dir == "":
		case fsx.IsFile(filepath.Join(dir, "SKILL.md")):
			name := filepath.Base(dir)
			if dir == plugin.dir {
				name = plugin.name
			}
			r.skillFolder(dir, name, optPlugins, plugin.name)
		default:
			r.skillFolders(dir, optPlugins, plugin.name)
		}
	}
}

// pluginFiles loads commands, subagents, or output styles from manifest entries or default directories.
func (r *reading) pluginFiles(plugin installed, manifest map[string]any, from, key, folder string, kind form) {
	value, keyed := manifest[key]
	if !keyed {
		dir := filepath.Join(plugin.dir, folder)
		for _, path := range markdown(dir) {
			r.skillOf(path, named(dir, path), "", fsx.Tilde(path)+", plugin "+plugin.id, kind, plugin.name)
		}
		return
	}
	if entries, ok := value.(map[string]any); ok {
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			entry, _ := entries[name].(map[string]any)
			described, at := migrate.Text(entry["description"]), from+", "+key+"."+name
			if content, ok := entry["content"].(string); ok {
				r.skillText(content, name, described, at, kind, plugin.name)
			} else if path := inside(plugin.dir, migrate.Text(entry["source"])); path != "" {
				r.skillOf(path, name, described, at, kind, plugin.name)
			}
		}
		return
	}
	for _, item := range listed(value) {
		rel, _ := item.(string)
		path := inside(plugin.dir, rel)
		switch {
		case path == "":
		case fsx.IsDir(path):
			for _, file := range markdown(path) {
				r.skillOf(file, named(path, file), "", fsx.Tilde(file)+", plugin "+plugin.id, kind, plugin.name)
			}
		case fsx.IsFile(path):
			r.skillOf(path, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "", fsx.Tilde(path)+", plugin "+plugin.id, kind,
				plugin.name)
		}
	}
}

// pluginHooks merges hooks from hooks/hooks.json and manifest hook declarations.
func (r *reading) pluginHooks(plugin installed, manifest map[string]any, from string) {
	files := []string{filepath.Join(plugin.dir, "hooks", "hooks.json")}
	var inline []map[string]any
	for _, item := range listed(manifest["hooks"]) {
		switch v := item.(type) {
		case string:
			if path := inside(plugin.dir, v); path != "" && !slices.Contains(files, path) {
				files = append(files, path)
			}
		case map[string]any:
			inline = append(inline, v)
		}
	}
	for _, path := range files {
		file, err := migrate.ReadJSON(path)
		switch {
		case err != nil:
			r.note(err.Error() + "; skipping hooks for plugin " + plugin.id + ".")
		case file != nil:
			r.hooks(file, fsx.Tilde(path)+", hooks", optPlugins, &plugin)
		}
	}
	for _, events := range inline {
		r.hooks(map[string]any{"hooks": events}, from+", hooks", optPlugins, &plugin)
	}
}
