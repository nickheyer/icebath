// Package migrate imports Claude Code settings, credentials, hooks, MCP servers, skills, plugins, and sessions.
package migrate

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Name identifies Claude Code in migration records and CLI commands.
const Name = "claude-code"

const title = "Claude Code"

// Category directory for imported Claude Code skills.
const category = "claude-code"

// Migration option identifiers for Claude Code.
const (
	optMemory       = "memory"
	optModel        = "model"
	optKeys         = "keys"
	optSignIn       = "sign-in"
	optVariables    = "variables"
	optPermissions  = "permissions"
	optApprovals    = "approvals"
	optHooks        = "hooks"
	optServers      = "servers"
	optProjects     = "project-servers"
	optSkills       = "skills"
	optCommands     = "commands"
	optAgents       = "agents"
	optOutputStyles = "output-styles"
	optPlugins      = "plugins"
	optSessions     = "sessions"
)

var options = []migrate.Option{
	{ID: optMemory, Title: "Instructions and rules", About: "Your CLAUDE.md and rules as agent notes"},
	{ID: optModel, Title: "Model and thinking", About: "Default model and thinking effort"},
	{ID: optKeys, Title: "Keys", About: "API keys from settings into the profile .env", Keys: true},
	{ID: optSignIn, Title: "Claude sign-in", About: "Claude account reusing your Claude Code sign-in"},
	{ID: optVariables, Title: "Variables", About: "Settings environment variables used by icebath"},
	{ID: optPermissions, Title: "Allowed commands", About: "Allowed and denied command rules"},
	{ID: optApprovals, Title: "How it asks", About: "Permission mode mapped to approval mode"},
	{ID: optHooks, Title: "Hooks", About: "Event commands imported as hooks requiring approval"},
	{ID: optServers, Title: "MCP servers", About: "MCP servers with secrets and keys"},
	{ID: optProjects, Title: "Project MCP servers", About: "Project MCP servers imported for all sessions", Off: true},
	{ID: optSkills, Title: "Skills", About: "Custom skills scanned before import"},
	{ID: optCommands, Title: "Slash commands", About: "Slash commands converted to skills"},
	{ID: optAgents, Title: "Subagents", About: "Subagents converted to role skills"},
	{ID: optOutputStyles, Title: "Output styles", About: "Output styles converted to skills"},
	{ID: optPlugins, Title: "Plugins", About: "Skills, commands, subagents, hooks, and servers from enabled plugins"},
	{ID: optSessions, Title: "Sessions", About: "Conversations imported as sessions"},
}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "instructions, model, keys and sign-in, permissions, hooks, MCP servers, skills, commands, subagents, plugins, and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{{Name: "no-keys", Title: "Everything but keys", Options: every(optKeys)}},
	}})
}

// every returns all default-enabled option IDs excluding leave.
func every(leave ...string) []string {
	var out []string
	for _, option := range options {
		if !slices.Contains(leave, option.ID) && !option.Off {
			out = append(out, option.ID)
		}
	}
	return out
}

// folder returns the Claude Code config directory from CLAUDE_CONFIG_DIR or ~/.claude.
func folder(cfg *config.Config) string {
	return fsx.ExpandFrom(cmp.Or(strings.TrimSpace(cfg.Getenv("CLAUDE_CONFIG_DIR")), filepath.Join("~", ".claude")), cfg.Getenv)
}

// state returns the path to .claude.json inside dir or in its parent directory.
func state(dir string) string {
	if inside := filepath.Join(dir, ".claude.json"); fsx.IsFile(inside) {
		return inside
	}
	return filepath.Join(filepath.Dir(dir), ".claude.json")
}

func find(cfg *config.Config) []migrate.Place {
	dir := folder(cfg)
	if fsx.IsDir(dir) || fsx.IsFile(state(dir)) {
		return []migrate.Place{{Path: dir, Label: "Claude Code config directory"}}
	}
	return nil
}

// reading accumulates migration items and diagnostics while scanning a Claude Code config directory.
type reading struct {
	cfg   *config.Config
	root  string
	ask   migrate.Ask
	setup migrate.Setup
	// Parsed settings.json and .claude.json maps.
	settings, state         map[string]any
	settingsPath, statePath string
	// MCP server and tool denial rules carried over to MCP server entries.
	denied []string
}

func (r *reading) add(thing migrate.Thing) {
	r.setup.Things = append(r.setup.Things, thing)
}

func (r *reading) note(text string) {
	r.setup.Notes = append(r.setup.Notes, text)
}

func (r *reading) left(text string) {
	r.setup.Left = append(r.setup.Left, text)
}

// from formats a settings source path for display.
func (r *reading) from(names ...string) string {
	return fsx.Tilde(r.settingsPath) + ", " + strings.Join(names, ".")
}

func read(_ context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	r := &reading{cfg: cfg, root: place.Path, ask: ask, settingsPath: filepath.Join(place.Path, "settings.json"), statePath: state(place.Path)}
	var err error
	if r.settings, err = migrate.ReadJSON(r.settingsPath); err != nil {
		r.note(err.Error() + "; skipping settings.")
	}
	if r.state, err = migrate.ReadJSON(r.statePath); err != nil {
		r.note(err.Error() + "; skipping servers, API key, and projects.")
	}
	if r.settings == nil {
		r.settings = map[string]any{}
	}
	if r.state == nil {
		r.state = map[string]any{}
	}
	r.memory()
	r.model()
	r.keys()
	r.signIn()
	r.variables()
	r.permissions()
	r.approvals()
	r.hooks(r.settings, r.from("hooks"), optHooks, nil)
	r.servers()
	r.skills()
	r.plugins()
	r.sessions()
	r.unmapped()
	return r.setup, nil
}

// sessions discovers Claude Code JSONL transcripts for session import.
func (r *reading) sessions() {
	paths, _ := filepath.Glob(filepath.Join(r.root, "projects", "*", "*.jsonl"))
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	r.add(migrate.Thing{Key: "sessions/claude", Title: "Sessions", From: fsx.Tilde(filepath.Join(r.root, "projects")), Option: optSessions,
		Value: migrate.Sessions{Importer: "claude", Paths: paths}, Digest: migrate.Stamps(paths)})
}
