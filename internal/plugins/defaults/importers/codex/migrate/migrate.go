// Package migrate imports Codex CLI config, credentials, command rules, MCP servers, notify hooks, prompts, skills, and sessions.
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

// Name identifies Codex CLI in migration records and CLI commands.
const Name = "codex"

const title = "Codex CLI"

// Category directory for imported Codex skills.
const category = "codex"

// Form field name for selecting which Codex config profile to import.
const profileField = "profile"

// Migration option identifiers for Codex CLI.
const (
	optMemory    = "memory"
	optModel     = "model"
	optProviders = "providers"
	optKeys      = "keys"
	optSignIn    = "sign-in"
	optApprovals = "approvals"
	optRules     = "rules"
	optServers   = "servers"
	optHooks     = "notify"
	optPrompts   = "prompts"
	optSkills    = "skills"
	optSessions  = "sessions"
)

var options = []migrate.Option{
	{ID: optMemory, Title: "Instructions and memories", About: "AGENTS.md and memories as agent notes"},
	{ID: optModel, Title: "Model and reasoning", About: "Default model and reasoning effort"},
	{ID: optProviders, Title: "Own providers", About: "Custom providers from config.toml"},
	{ID: optKeys, Title: "Keys", About: "OpenAI API key into the profile .env", Keys: true},
	{ID: optSignIn, Title: "ChatGPT sign-in", About: "ChatGPT account reusing your Codex sign-in"},
	{ID: optApprovals, Title: "How it asks", About: "Approval policy mapped to approval mode"},
	{ID: optRules, Title: "Command rules", About: "Command prefix rules as allowlist and denylist"},
	{ID: optServers, Title: "MCP servers", About: "MCP servers with secrets and keys"},
	{ID: optHooks, Title: "Notify program", About: "Turn-end notify program imported as a hook requiring approval"},
	{ID: optPrompts, Title: "Prompts", About: "Custom prompts converted to skills"},
	{ID: optSkills, Title: "Skills", About: "Custom skills scanned before import"},
	{ID: optSessions, Title: "Sessions", About: "Conversations imported as sessions"},
}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "instructions, model, providers, keys and sign-in, approvals, rules, MCP servers, prompts, skills, and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{{Name: "no-keys", Title: "Everything but keys", Options: every(optKeys)}},
		Fields: []migrate.Field{{Name: profileField, Title: "Profile",
			About: "Profile in config.toml to import (defaults to the configured default profile)."}},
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

// folder returns the Codex home directory from CODEX_HOME or ~/.codex.
func folder(cfg *config.Config) string {
	return fsx.ExpandFrom(cmp.Or(strings.TrimSpace(cfg.Getenv("CODEX_HOME")), filepath.Join("~", ".codex")), cfg.Getenv)
}

func find(cfg *config.Config) []migrate.Place {
	if dir := folder(cfg); fsx.IsDir(dir) {
		return []migrate.Place{{Path: dir, Label: "Codex CLI config directory"}}
	}
	return nil
}

// reading accumulates migration items and diagnostics while scanning a Codex CLI directory.
type reading struct {
	root  string
	ask   migrate.Ask
	setup migrate.Setup
	// Raw config.toml and effective config after merging the selected profile.
	raw, config map[string]any
	configPath  string
	profile     string
	// Parsed auth.json contents.
	auth     map[string]any
	authPath string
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

// from formats a config source path, including the active profile table when overridden.
func (r *reading) from(names ...string) string {
	if r.profile != "" {
		if _, ok := migrate.Table(migrate.Table(r.raw, "profiles"), r.profile)[names[0]]; ok {
			names = append([]string{"profiles", r.profile}, names...)
		}
	}
	return fsx.Tilde(r.configPath) + ", " + strings.Join(names, ".")
}

func read(_ context.Context, _ *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	r := &reading{root: place.Path, ask: ask, configPath: filepath.Join(place.Path, "config.toml"), authPath: filepath.Join(place.Path, "auth.json")}
	raw, err := migrate.ReadTOML(r.configPath)
	if err != nil {
		r.note(err.Error() + "; skipping config settings.")
	}
	if raw == nil {
		raw = map[string]any{}
	}
	r.raw, r.config = raw, r.laid(raw)
	if r.auth, err = migrate.ReadJSON(r.authPath); err != nil {
		r.note(err.Error() + "; skipping API key and sign-in.")
	}
	r.memory()
	r.providers()
	r.model()
	r.keys()
	r.approvals()
	r.rules()
	r.servers()
	r.notify()
	r.prompts()
	r.skills()
	r.sessions()
	r.unmapped()
	return r.setup, nil
}

// laid overlays the selected or default Codex profile onto raw top-level settings.
func (r *reading) laid(raw map[string]any) map[string]any {
	profiles := migrate.Table(raw, "profiles")
	r.profile = cmp.Or(strings.TrimSpace(r.ask.Values[profileField]), migrate.Text(raw["profile"]))
	out := map[string]any{}
	for key, value := range raw {
		out[key] = value
	}
	if r.profile == "" {
		return out
	}
	chosen, ok := profiles[r.profile].(map[string]any)
	if !ok {
		var names []string
		for name := range profiles {
			names = append(names, name)
		}
		slices.Sort(names)
		r.note("Profile " + r.profile + " was not found in config.toml; using top-level settings only. Available profiles: " +
			cmp.Or(strings.Join(names, ", "), "none") + ".")
		r.profile = ""
		return out
	}
	for key, value := range chosen {
		out[key] = value
	}
	return out
}

// sessions discovers Codex rollout JSONL files for session import.
func (r *reading) sessions() {
	var paths []string
	walk(filepath.Join(r.root, "sessions"), func(path string) {
		if base := filepath.Base(path); strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl") {
			paths = append(paths, path)
		}
	})
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	r.add(migrate.Thing{Key: "sessions/codex", Title: "Sessions", From: fsx.Tilde(filepath.Join(r.root, "sessions")), Option: optSessions,
		Value: migrate.Sessions{Importer: "codex", Paths: paths}, Digest: migrate.Stamps(paths)})
}
