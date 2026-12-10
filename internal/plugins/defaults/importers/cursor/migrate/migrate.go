// Package migrate imports Cursor instructions, rules, MCP servers, skills, and CLI command permissions.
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

// Name identifies Cursor in migration records and CLI commands.
const Name = "cursor"

// Migration option identifiers for Cursor.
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
		About: "instructions, rules, MCP servers, skills, and allowed CLI commands",
		Find:  find,
		Read:  read,
		Options: []migrate.Option{
			{ID: instructions, Title: "Instructions and rules", About: "AGENTS.md and rules as agent notes"},
			{ID: servers, Title: "MCP servers", About: "Servers from mcp.json with secrets and keys"},
			{ID: projects, Title: "Project MCP servers", About: "Project MCP servers imported for all sessions", Off: true},
			{ID: skills, Title: "Skills", About: "Skills scanned before import"},
			{ID: commands, Title: "Allowed commands", About: "Allowed and denied shell commands as allowlist rules"},
		},
	}})
}

// folder returns the Cursor configuration directory (~/.cursor).
func folder(cfg *config.Config) string {
	return filepath.Join(migrate.Home(cfg), ".cursor")
}

func find(cfg *config.Config) []migrate.Place {
	if dir := folder(cfg); fsx.IsDir(dir) {
		return []migrate.Place{{Path: dir, Label: "Cursor config directory"}}
	}
	return nil
}

// appData returns Cursor's OS-specific application data directory.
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

// workspaces returns deduplicated existing workspace paths from Cursor's workspaceStorage.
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

// rules returns sorted .md and .mdc rule file paths beneath dir.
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
	// Import global AGENTS.md and Cursor rules as agent notes.
	for _, path := range append([]string{filepath.Join(root, "AGENTS.md")}, rules(filepath.Join(root, "rules"))...) {
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		if entries := migrate.Entries(text); len(entries) > 0 {
			rel, _ := filepath.Rel(root, path)
			setup.Things = append(setup.Things, migrate.Thing{Key: "memory/" + filepath.ToSlash(rel), Title: filepath.ToSlash(rel) + " notes",
				From: fsx.Tilde(path), Option: instructions, Value: migrate.Memory{Entries: entries}})
		}
	}
	mcp := filepath.Join(root, "mcp.json")
	if file, err := migrate.ReadJSON(mcp); err != nil {
		setup.Notes = append(setup.Notes, err.Error()+"; skipping MCP servers.")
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
			thing.Note = "Scoped to " + fsx.Tilde(project) + " in Cursor; available across all profile sessions in icebath."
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
		setup.Notes = append(setup.Notes, "Project .cursor/rules and .cursorrules remain in their project directories where the agent reads "+
			"them automatically.")
	}
	setup.Left = append(setup.Left, "Cursor chats, sign-in, and provider keys are stored in its internal database and are not imported; "+
		"configure providers on the Providers page.")
	return setup, nil
}

// permissions imports Shell(...) allow/deny entries from Cursor's cli-config.json, skipping file rules.
func permissions(path string, setup *migrate.Setup) []migrate.Thing {
	file, err := migrate.ReadJSON(path)
	if err != nil {
		setup.Notes = append(setup.Notes, err.Error()+"; skipping CLI command rules.")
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
				// Skip empty Shell() entries rather than expanding to a wildcard.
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
		setup.Left = append(setup.Left, "File read/write permission rules are not gated by command approvals in icebath: "+
			strings.Join(files, ", ")+".")
	}
	return out
}
