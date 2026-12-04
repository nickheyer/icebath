package migrate

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Finds the markdown files below a folder at any depth, sorted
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

// What a markdown file of Claude Code turns into as a skill: a slash command, a subagent or an output style
type form struct {
	// Which option it comes with, and what one is called
	option, noun string
	// What the skill opens with, before the text of the file, %s its name
	lead string
}

var (
	commandForm = form{optCommands, "Command", "Do as the slash command /%s of Claude Code did. What the user asked with it stands for " +
		"$ARGUMENTS below, and its words one by one for $1, $2 and on."}
	agentForm = form{optAgents, "Subagent", "Take on the role of the subagent %s of Claude Code for the task at hand, as it is " +
		"written below."}
	styleForm = form{optOutputStyles, "Output style", "Answer in the style %s of Claude Code, as it is written below, while the " +
		"task asks for it."}
)

// A markdown file of Claude Code as a skill of the name: its description the one given, otherwise that of its front matter, otherwise its
// first line, and what it is said at its top
func (r *reading) skillOf(path, name, described, from string, kind form, plugin string) {
	text, err := migrate.ReadText(path)
	if err != nil {
		r.note("icebath could not read " + fsx.Tilde(path) + ", so it stays out.")
		return
	}
	r.skillText(text, name, described, from, kind, plugin)
}

// The text of a command, a subagent or a style of Claude Code as a skill of the name, as skillOf makes one of a file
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
		thing.Option, thing.Title = optPlugins, thing.Title+" of the plugin "+plugin
	}
	if len(migrate.Texts(fields["allowed-tools"]))+len(migrate.Texts(fields["tools"])) > 0 {
		thing.Note = "Claude Code let it use only some tools; here it may use every tool the agent has."
	}
	r.add(thing)
}

// The name of a file of a folder of commands, subagents or styles: its path inside without .md, a folder's name joined to it
func named(dir, path string) string {
	rel, _ := filepath.Rel(dir, path)
	rel = strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
	return strings.ReplaceAll(rel, "/", "-")
}

// Skills of a folder of skills, each a folder holding SKILL.md
func (r *reading) skillFolders(root, option, plugin string) {
	for _, dir := range migrate.SkillFolders(root, false) {
		r.skillFolder(dir, filepath.Base(dir), option, plugin)
	}
}

// The skill of a folder holding SKILL.md, by the name given. One of a plugin named for it, and the plugin's name alone for a plugin that is
// one skill
func (r *reading) skillFolder(dir, name, option, plugin string) {
	slug := migrate.Slug(name, "skill")
	title := "Skill " + name
	if plugin != "" {
		if name != plugin {
			slug = migrate.Slug(plugin+"-"+name, "skill")
		}
		title += " of the plugin " + plugin
	}
	r.add(migrate.Thing{Key: "skill/" + slug, Title: title, From: fsx.Tilde(dir), Option: option,
		Value: migrate.Skill{Name: slug, Folder: dir, Category: category}, Digest: migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__",
			".venv")})
}

// Your skills, slash commands, subagents and output styles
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

// What a field of a plugin's manifest holds: its one value, or each value of its list, in order
func listed(value any) []any {
	switch v := value.(type) {
	case nil:
		return nil
	case []any:
		return v
	}
	return []any{value}
}

// A path a plugin's manifest gives, as Claude Code reads it inside the plugin's folder. Empty for none and for one that leads out of it,
// which Claude Code does not load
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

// A plugin Claude Code installed: its name and marketplace, and its folder
type installed struct {
	id, name, dir string
}

// The plugins Claude Code installed, of the first and the second form of its list, those it has on in its settings apart
func (r *reading) installed() (on, off []installed) {
	path := filepath.Join(r.root, "plugins", "installed_plugins.json")
	list, err := migrate.ReadJSON(path)
	if err != nil {
		r.note(err.Error() + ", so its plugins stay out.")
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
			// The second form lists an install of each scope, the user's first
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
			r.left("The plugin " + id + " is on in its settings but not installed, so nothing of it comes.")
		}
	}
	return on, off
}

// Skills, commands, subagents, output styles, hooks and servers of each plugin Claude Code has on, where its manifest puts them as well
// as in their folders, those off said
func (r *reading) plugins() {
	on, off := r.installed()
	for _, plugin := range on {
		path := filepath.Join(plugin.dir, ".claude-plugin", "plugin.json")
		manifest, err := migrate.ReadJSON(path)
		if err != nil {
			r.note(err.Error() + ", so of the plugin " + plugin.id + " only what its usual folders hold comes.")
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
		r.note("Plugins Claude Code has installed but off stay out: " + strings.Join(ids, ", ") + ".")
	}
}

// Skills of a plugin, as Claude Code loads them: those of its skills folder and of each folder its manifest adds, a folder of skills or
// one skill's folder, "." its own folder. The plugin itself as one skill when it holds SKILL.md with neither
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

// Commands, subagents or output styles of a plugin as skills: those its manifest names under the key in place of its folder of them, each a
// file, a folder of files or, for commands, an entry holding its file or its text. Otherwise those of the folder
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

// Hooks of a plugin, as Claude Code merges them: those of its hooks/hooks.json, then those its manifest gives, a file of them or the
// hooks themselves, or a list of both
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
			r.note(err.Error() + ", so the hooks of the plugin " + plugin.id + " it holds stay out.")
		case file != nil:
			r.hooks(file, fsx.Tilde(path)+", hooks", optPlugins, &plugin)
		}
	}
	for _, events := range inline {
		r.hooks(map[string]any{"hooks": events}, from+", hooks", optPlugins, &plugin)
	}
}
