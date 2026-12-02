// The setup of Codex CLI beyond its sessions: its instructions and memories, model, provider and reasoning of the profile it uses, keys and
// sign-in, approval policy, command rules, MCP servers, its notify program, prompts and skills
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

// How the record and /migrate call Codex CLI
const Name = "codex"

// What the program is called
const title = "Codex CLI"

// Folder of the skills it brings
const category = "codex"

// Value the person may give: the profile of its config.toml to take
const profileField = "profile"

// Options of Codex's setup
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
	{ID: optMemory, Title: "Instructions and memories", About: "Its AGENTS.md and memories, as the agent's notes"},
	{ID: optModel, Title: "Model and reasoning", About: "The model it answered with and how hard it reasoned"},
	{ID: optProviders, Title: "Providers of its own", About: "Providers its config adds, at their addresses"},
	{ID: optKeys, Title: "Keys", About: "Its OpenAI API key, into the profile's .env", Keys: true},
	{ID: optSignIn, Title: "ChatGPT sign-in", About: "An account of ChatGPT that uses the sign-in Codex keeps"},
	{ID: optApprovals, Title: "How it asks", About: "Its approval policy, as the approval mode"},
	{ID: optRules, Title: "Command rules", About: "Commands its rules allow or forbid, as the allowlist and the denylist"},
	{ID: optServers, Title: "MCP servers", About: "Its servers, their secrets with keys"},
	{ID: optHooks, Title: "Notify program", About: "The program it ran when a turn ended, as a hook you allow"},
	{ID: optPrompts, Title: "Prompts", About: "Your prompts, as skills"},
	{ID: optSkills, Title: "Skills", About: "Your skills, scanned before they come"},
	{ID: optSessions, Title: "Sessions", About: "Its conversations, as sessions here"},
}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "its instructions, model, providers, keys and sign-in, approvals, rules, MCP servers, prompts, skills and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{{Name: "no-keys", Title: "Everything but keys", Options: every(optKeys)}},
		Fields: []migrate.Field{{Name: profileField, Title: "Profile",
			About: "Which profile of its config.toml to take, the one it uses by default when none is given."}},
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

// Where Codex keeps its setup as the profile's environment names it: CODEX_HOME, else .codex in the home folder
func folder(cfg *config.Config) string {
	return fsx.ExpandFrom(cmp.Or(strings.TrimSpace(cfg.Getenv("CODEX_HOME")), filepath.Join("~", ".codex")), cfg.Getenv)
}

func find(cfg *config.Config) []migrate.Place {
	if dir := folder(cfg); fsx.IsDir(dir) {
		return []migrate.Place{{Path: dir, Label: "the folder of Codex CLI"}}
	}
	return nil
}

// What one reading of Codex's setup works with and finds
type reading struct {
	root  string
	ask   migrate.Ask
	setup migrate.Setup
	// Its config.toml as written, with the profile it uses laid over it, the profile, and where it was read from
	raw, config map[string]any
	configPath  string
	profile     string
	// Its auth.json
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

// Where a value of its config comes from, as a person reads it: the profile's table when the profile sets it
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
		r.note(err.Error() + ", so what its config sets stays out.")
	}
	if raw == nil {
		raw = map[string]any{}
	}
	r.raw, r.config = raw, r.laid(raw)
	if r.auth, err = migrate.ReadJSON(r.authPath); err != nil {
		r.note(err.Error() + ", so its key and sign-in stay out.")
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

// Its config with the profile laid over it: the one the person names, else the one its config names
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
		r.note("Its config has no profile " + r.profile + ", so its settings outside the profiles come. Its profiles: " +
			cmp.Or(strings.Join(names, ", "), "none") + ".")
		r.profile = ""
		return out
	}
	for key, value := range chosen {
		out[key] = value
	}
	return out
}

// Lists the sessions of Codex, as its session importer reads them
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
