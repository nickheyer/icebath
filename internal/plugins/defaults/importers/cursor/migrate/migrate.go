// The setup of Cursor: its instructions and user rules, its MCP servers and those of the projects it opened, its skills, and the
// commands its command-line agent may run
package migrate

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the record and /migrate call Cursor
const Name = "cursor"

// Options of Cursor's setup
const (
	instructions = "instructions"
	servers      = "servers"
	projects     = "project-servers"
	skills       = "skills"
	commands     = "commands"
)

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:  Name,
		Title: "Cursor",
		About: "its instructions and rules, MCP servers, skills and the commands its agent may run",
		Find:  find,
		Read:  read,
		Options: []migrate.Option{
			{ID: instructions, Title: "Instructions and rules", About: "AGENTS.md and your rules, as the agent's notes"},
			{ID: servers, Title: "MCP servers", About: "The servers of mcp.json, their secrets with keys"},
			{ID: projects, Title: "MCP servers of projects", About: "Servers of the projects Cursor opened, for every session here", Off: true},
			{ID: skills, Title: "Skills", About: "Skills of its folder, scanned before they come"},
			{ID: commands, Title: "Commands its agent may run", About: "Its allowed and denied shell commands, as the allowlist here"},
		},
	}})
}

// Cursor's folder under the home folder of the profile's environment, the same on every computer
func folder(cfg *config.Config) string {
	return filepath.Join(migrate.Home(cfg), ".cursor")
}

func find(cfg *config.Config) []migrate.Place {
	if dir := folder(cfg); fsx.IsDir(dir) {
		return []migrate.Place{{Path: dir, Label: "the folder of Cursor"}}
	}
	return nil
}

// Folder of the editor's own data as the profile's environment names it: Application Support on macOS, the roaming app data on Windows,
// the config folder elsewhere
func appData(cfg *config.Config) string {
	home := migrate.Home(cfg)
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Cursor")
	case "windows":
		if roaming := cfg.Getenv("APPDATA"); roaming != "" {
			return filepath.Join(roaming, "Cursor")
		}
		return filepath.Join(home, "AppData", "Roaming", "Cursor")
	}
	if configHome := cfg.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return filepath.Join(configHome, "Cursor")
	}
	return filepath.Join(home, ".config", "Cursor")
}

// Folders of the projects the editor opened, each once, those still there, from what it keeps of each workspace
func workspaces(cfg *config.Config) []string {
	storage := filepath.Join(appData(cfg), "User", "workspaceStorage")
	entries, err := os.ReadDir(storage)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		workspace, err := migrate.ReadJSON(filepath.Join(storage, entry.Name(), "workspace.json"))
		if err != nil || workspace == nil {
			continue
		}
		address, err := url.Parse(migrate.Text(workspace["folder"]))
		if err != nil || address.Scheme != "file" {
			continue
		}
		path := filepath.FromSlash(address.Path)
		if runtime.GOOS == "windows" {
			path = strings.TrimPrefix(path, `\`)
		}
		if fsx.IsDir(path) && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// Finds the files of rules below the folder of the rules, at any depth, markdown or Cursor's own
func rules(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && (strings.HasSuffix(path, ".md") || strings.HasSuffix(path, ".mdc")) {
			out = append(out, path)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

func read(_ context.Context, cfg *config.Config, place migrate.Place, _ migrate.Ask) (migrate.Setup, error) {
	root := place.Path
	var setup migrate.Setup
	// What the agent should keep in mind, from the instructions of the folder and every rule
	for _, path := range append([]string{filepath.Join(root, "AGENTS.md")}, rules(filepath.Join(root, "rules"))...) {
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		if entries := migrate.Entries(text); len(entries) > 0 {
			rel, _ := filepath.Rel(root, path)
			setup.Things = append(setup.Things, migrate.Thing{Key: "memory/" + filepath.ToSlash(rel), Title: "Notes of " + filepath.ToSlash(rel),
				From: fsx.Tilde(path), Option: instructions, Value: migrate.Memory{Entries: entries}})
		}
	}
	mcp := filepath.Join(root, "mcp.json")
	if file, err := migrate.ReadJSON(mcp); err != nil {
		setup.Notes = append(setup.Notes, err.Error()+", so its MCP servers stay out.")
	} else {
		for _, server := range migrate.ServersOf(migrate.Table(file, "mcpServers")) {
			setup.Things = append(setup.Things, migrate.ServerThing(server, fsx.Tilde(mcp)+", mcpServers."+server.Name, servers))
		}
	}
	opened := workspaces(cfg)
	for _, project := range opened {
		path := filepath.Join(project, ".cursor", "mcp.json")
		file, err := migrate.ReadJSON(path)
		if err != nil || file == nil {
			continue
		}
		for _, server := range migrate.ServersOf(migrate.Table(file, "mcpServers")) {
			thing := migrate.ServerThing(server, fsx.Tilde(path)+", mcpServers."+server.Name, projects)
			thing.Key = "server/" + migrate.Slug(filepath.Base(project), "project") + "/" + migrate.Slug(server.Name, "server")
			thing.Note = "Cursor started it in " + fsx.Tilde(project) + " alone; here every session of the profile has it."
			setup.Things = append(setup.Things, thing)
		}
	}
	for _, dir := range migrate.SkillFolders(filepath.Join(root, "skills"), true) {
		name := filepath.Base(dir)
		setup.Things = append(setup.Things, migrate.Thing{Key: "skill/" + migrate.Slug(name, "skill"), Title: "Skill " + name, From: fsx.Tilde(dir),
			Option: skills, Value: migrate.Skill{Name: name, Folder: dir, Category: Name}, Digest: migrate.TreeDigest(dir)})
	}
	setup.Things = append(setup.Things, permissions(filepath.Join(root, "cli-config.json"), &setup)...)
	if len(opened) > 0 {
		setup.Notes = append(setup.Notes, "The rules of each project, its .cursor/rules and .cursorrules, stay where they are: the agent reads "+
			"them when it works in that project.")
	}
	setup.Left = append(setup.Left, "Cursor's chats, its sign-in and the keys you gave it are kept in its own database, which icebath does "+
		"not read; sign in to a provider on the Providers page.")
	return setup, nil
}

// Rules of the commands Cursor's command-line agent may run without asking, and those it never runs: each Shell(command) a command and
// that command with any arguments; the reads and writes of files it allows have no rule here
func permissions(path string, setup *migrate.Setup) []migrate.Thing {
	file, err := migrate.ReadJSON(path)
	if err != nil {
		setup.Notes = append(setup.Notes, err.Error()+", so the commands its agent may run stay out.")
		return nil
	}
	allowed := migrate.Table(file, "permissions")
	var out []migrate.Thing
	var files []string
	for _, list := range []struct {
		key  string
		deny bool
	}{{"allow", false}, {"deny", true}} {
		for _, token := range migrate.Texts(allowed[list.key]) {
			inner, ok := strings.CutPrefix(token, "Shell(")
			command := strings.TrimSpace(strings.TrimSuffix(inner, ")"))
			switch {
			case !ok || !strings.HasSuffix(inner, ")"):
				files = append(files, token)
				continue
			case command == "":
				// A rule that names no command is no rule of a command, never one of every command with any arguments
				continue
			}
			for _, pattern := range []string{command, command + " *"} {
				key := "rule/allow/" + pattern
				title := "Run " + pattern + " without asking"
				if list.deny {
					key, title = "rule/deny/"+pattern, "Never run "+pattern
				}
				out = append(out, migrate.Thing{Key: key, Title: title, From: fsx.Tilde(path) + ", permissions." + list.key, Option: commands,
					Value: migrate.Rule{Pattern: pattern, Deny: list.deny}})
			}
		}
	}
	if len(files) > 0 {
		setup.Left = append(setup.Left, "Rules of the files Cursor's agent may read and write, which approvals here do not gate: "+
			strings.Join(files, ", ")+".")
	}
	return out
}
