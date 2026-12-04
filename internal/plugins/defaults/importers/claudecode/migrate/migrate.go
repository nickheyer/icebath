// The setup of Claude Code beyond its sessions: its instructions and rules, model and thinking, keys and sign-in, the variables of its
// settings, the commands it may run, how it asks, its hooks, its MCP servers of every scope, its skills, slash commands, subagents and
// output styles, and those of the plugins it has on
package migrate

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the record and /migrate call Claude Code
const Name = "claude-code"

// What the program is called
const title = "Claude Code"

// Folder of the skills it brings
const category = "claude-code"

// Options of Claude Code's setup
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
	{ID: optMemory, Title: "Instructions and rules", About: "Your CLAUDE.md and rules, as the agent's notes"},
	{ID: optModel, Title: "Model and thinking", About: "The model it answered with and how hard it thought"},
	{ID: optKeys, Title: "Keys", About: "Its API key and the keys of its settings, into the profile's .env", Keys: true},
	{ID: optSignIn, Title: "Claude sign-in", About: "An account of Claude that uses the sign-in Claude Code keeps"},
	{ID: optVariables, Title: "Variables", About: "Variables of its settings that something here reads"},
	{ID: optPermissions, Title: "Allowed commands", About: "Its allowed and denied commands, as the allowlist and the denylist"},
	{ID: optApprovals, Title: "How it asks", About: "Its permission mode, as the approval mode"},
	{ID: optHooks, Title: "Hooks", About: "Commands it ran on its events, as hooks you allow one by one"},
	{ID: optServers, Title: "MCP servers", About: "Your servers, their secrets with keys"},
	{ID: optProjects, Title: "Project MCP servers", About: "Servers of the projects it worked in, for every session here", Off: true},
	{ID: optSkills, Title: "Skills", About: "Your skills, scanned before they come"},
	{ID: optCommands, Title: "Slash commands", About: "Your commands, as skills"},
	{ID: optAgents, Title: "Subagents", About: "Your subagents, as skills that take on their role"},
	{ID: optOutputStyles, Title: "Output styles", About: "Your styles of answering, as skills"},
	{ID: optPlugins, Title: "Plugins", About: "Skills, commands, subagents, hooks and servers of the plugins it has on"},
	{ID: optSessions, Title: "Sessions", About: "Its conversations, as sessions here"},
}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "its instructions, model, keys and sign-in, permissions, hooks, MCP servers, skills, commands, subagents, plugins and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{{Name: "no-keys", Title: "Everything but keys", Options: every(optKeys)}},
	}})
}

// Options a preset takes: all that are on by default but those named
func every(leave ...string) []string {
	var out []string
	for _, option := range options {
		if !slices.Contains(leave, option.ID) && !option.Off {
			out = append(out, option.ID)
		}
	}
	return out
}

// Where Claude Code keeps its settings as the profile's environment names it: CLAUDE_CONFIG_DIR, otherwise .claude in the home folder
func folder(cfg *config.Config) string {
	return fsx.ExpandFrom(cmp.Or(strings.TrimSpace(cfg.Getenv("CLAUDE_CONFIG_DIR")), filepath.Join("~", ".claude")), cfg.Getenv)
}

// File of Claude Code's state beside its settings: .claude.json in its folder when CLAUDE_CONFIG_DIR moved it there, otherwise in the
// folder above it, the home folder
func state(dir string) string {
	if inside := filepath.Join(dir, ".claude.json"); fsx.IsFile(inside) {
		return inside
	}
	return filepath.Join(filepath.Dir(dir), ".claude.json")
}

func find(cfg *config.Config) []migrate.Place {
	dir := folder(cfg)
	if fsx.IsDir(dir) || fsx.IsFile(state(dir)) {
		return []migrate.Place{{Path: dir, Label: "the folder of Claude Code"}}
	}
	return nil
}

// What one reading of Claude Code's setup works with and finds
type reading struct {
	cfg   *config.Config
	root  string
	ask   migrate.Ask
	setup migrate.Setup
	// Its settings.json, and its .claude.json beside it
	settings, state         map[string]any
	settingsPath, statePath string
	// Rules of its settings that deny MCP servers or their tools, which the servers come with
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

// Where a value of its settings comes from, as a user reads it
func (r *reading) from(names ...string) string {
	return fsx.Tilde(r.settingsPath) + ", " + strings.Join(names, ".")
}

func read(_ context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	r := &reading{cfg: cfg, root: place.Path, ask: ask, settingsPath: filepath.Join(place.Path, "settings.json"), statePath: state(place.Path)}
	var err error
	if r.settings, err = migrate.ReadJSON(r.settingsPath); err != nil {
		r.note(err.Error() + ", so what its settings set stays out.")
	}
	if r.state, err = migrate.ReadJSON(r.statePath); err != nil {
		r.note(err.Error() + ", so its servers, API key and projects stay out.")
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

// Lists the sessions of Claude Code, as its session importer reads them
func (r *reading) sessions() {
	paths, _ := filepath.Glob(filepath.Join(r.root, "projects", "*", "*.jsonl"))
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	r.add(migrate.Thing{Key: "sessions/claude", Title: "Sessions", From: fsx.Tilde(filepath.Join(r.root, "projects")), Option: optSessions,
		Value: migrate.Sessions{Importer: "claude", Paths: paths}, Digest: migrate.Stamps(paths)})
}
