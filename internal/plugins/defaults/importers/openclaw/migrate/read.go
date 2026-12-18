package migrate

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Category directory for imported OpenClaw skills.
const category = "openclaw"

// reading accumulates migration items and diagnostics while scanning an OpenClaw directory.
type reading struct {
	root string
	// External workspace directory configured outside root, or empty if none.
	workspace string
	// Parsed OpenClaw settings JSON, .env values, and resolved user home directory.
	settings map[string]any
	env      map[string]string
	home     string
	ask      migrate.Ask
	setup    migrate.Setup
	// Settings file path loaded.
	source string
}

// Settings filenames checked in preference order.
var settingsFiles = []string{"openclaw.json", "clawdbot.json", "moltbot.json"}

// Matches legacy OpenClaw brand names for replacement in imported instructions and notes, compiled on first use.
var brand = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)\b(open[\s-]?claw|clawdbot|moltbot)\b`) })

// rebrand replaces OpenClaw, ClawdBot, and MoltBot brand references with icebath.
func rebrand(text string) string {
	return brand().ReplaceAllString(text, "icebath")
}

func read(_ context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	r := &reading{root: place.Path, ask: ask, home: migrate.Home(cfg)}
	for _, name := range settingsFiles {
		path := filepath.Join(r.root, name)
		settings, err := migrate.ReadJSON(path)
		if err != nil {
			r.setup.Notes = append(r.setup.Notes, err.Error()+"; skipping settings.")
			continue
		}
		if settings != nil {
			r.settings, r.source = settings, path
			break
		}
	}
	if r.settings == nil {
		r.settings, r.source = map[string]any{}, filepath.Join(r.root, settingsFiles[0])
	}
	r.env = map[string]string{}
	if data, err := os.ReadFile(filepath.Join(r.root, ".env")); err == nil {
		r.env, _ = config.ParseDotenv(data)
	}
	if ws := migrate.Text(dig(r.settings, "agents", "defaults", "workspace")); ws != "" {
		path := fsx.Resolved(fsx.ExpandFrom(ws, cfg.Getenv))
		if fsx.IsDir(path) && !fsx.Within(path, fsx.Resolved(r.root)) {
			r.workspace = path
		}
	}
	r.persona()
	r.memory()
	r.messaging()
	r.allowlist()
	r.skills()
	r.assets()
	r.channels()
	// Add custom providers before their keys so keys attach to the newly created provider accounts.
	r.providers()
	r.keys()
	r.model()
	r.voices()
	r.archive()
	r.servers()
	r.plugins()
	r.cron()
	r.hooks()
	r.agent()
	r.gateway()
	r.session()
	r.deep()
	r.browser()
	r.tools()
	r.approvals()
	r.kept("memory-backend", "memory", "memory-backend-config.json", "Memory backend configuration")
	r.kept("skills-config", "skills", "skills-registry-config.json", "Skills registry configuration")
	r.kept("ui-identity", "ui", "ui-identity-config.json", "UI and identity configuration")
	r.logging()
	r.sessions()
	r.setup.Notes = append(r.setup.Notes, "Process managers such as PM2 running OpenClaw are left untouched.",
		"After importing, archive the OpenClaw directory from the Migrate page or with /migrate clean openclaw so neither OpenClaw nor "+
			"the agent reuses it by mistake (it is renamed, never deleted).")
	return r.setup, nil
}

// dig traverses nested map keys in value, returning nil if any segment is missing.
func dig(value any, names ...string) any {
	for _, name := range names {
		table, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = table[name]
	}
	return value
}

// table returns the map at path names within value, or nil if absent.
func table(value any, names ...string) map[string]any {
	out, _ := dig(value, names...).(map[string]any)
	return out
}

// add appends a migration item to setup.
func (r *reading) add(thing migrate.Thing) {
	r.setup.Things = append(r.setup.Things, thing)
}

// candidate resolves the first existing workspace path across default, main, assistant, and external workspaces.
func (r *reading) candidate(rels ...string) string {
	for _, rel := range rels {
		if path := filepath.Join(r.root, filepath.FromSlash(rel)); fsx.Exists(path) {
			return path
		}
		if suffix, ok := strings.CutPrefix(rel, "workspace/"); ok {
			for _, variant := range []string{"workspace-main", "workspace-assistant"} {
				if path := filepath.Join(r.root, variant, filepath.FromSlash(suffix)); fsx.Exists(path) {
					return path
				}
			}
		} else if suffix, ok := strings.CutPrefix(rel, "workspace.default/"); ok {
			if path := filepath.Join(r.root, "workspace-main", filepath.FromSlash(suffix)); fsx.Exists(path) {
				return path
			}
		}
	}
	if r.workspace != "" {
		for _, rel := range rels {
			for _, prefix := range []string{"workspace/", "workspace.default/"} {
				if suffix, ok := strings.CutPrefix(rel, prefix); ok {
					if path := filepath.Join(r.workspace, filepath.FromSlash(suffix)); fsx.Exists(path) {
						return path
					}
				}
			}
		}
	}
	return ""
}

// file locates name in the OpenClaw workspace directories.
func (r *reading) file(name string) string {
	return r.candidate("workspace/"+name, "workspace.default/"+name)
}

// from formats a settings source location for display.
func (r *reading) from(names ...string) string {
	return fsx.Tilde(r.source) + ", " + strings.Join(names, ".")
}

// persona imports SOUL.md as agent identity and AGENTS.md as workspace instructions.
func (r *reading) persona() {
	if path := r.file("SOUL.md"); path != "" {
		if text, err := migrate.ReadText(path); err == nil && strings.TrimSpace(text) != "" {
			r.add(migrate.Thing{Key: "identity/soul", Title: "Persona", From: fsx.Tilde(path), Option: "soul",
				Value: migrate.Identity{Text: rebrand(text)}})
		}
	}
	if path := r.file("AGENTS.md"); path != "" {
		if text, err := migrate.ReadText(path); err == nil && strings.TrimSpace(text) != "" {
			folder := strings.TrimSpace(r.ask.Values[workspaceField])
			thing := migrate.Thing{Key: "instructions/agents", Title: "Workspace instructions", From: fsx.Tilde(path), Option: "workspace-agents",
				Value: migrate.Instructions{Folder: folder, Name: "AGENTS.md", Text: rebrand(text)}}
			if folder == "" {
				thing.Note = "Specify the target directory in Workspace folder so the agent reads it when working there."
			}
			r.add(thing)
		}
	}
}

// entries reads memory entries from a markdown file and rebrands OpenClaw references to icebath.
func entries(path string) []string {
	text, err := migrate.ReadText(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range migrate.Entries(text) {
		out = append(out, rebrand(entry))
	}
	return out
}

// memory imports MEMORY.md, USER.md, and daily memory markdown files.
func (r *reading) memory() {
	if path := r.file("MEMORY.md"); path != "" {
		if found := entries(path); len(found) > 0 {
			r.add(migrate.Thing{Key: "memory/memory", Title: "Long-term memory", From: fsx.Tilde(path), Option: "memory",
				Value: migrate.Memory{Entries: found}})
		}
	}
	if path := r.file("USER.md"); path != "" {
		if found := entries(path); len(found) > 0 {
			r.add(migrate.Thing{Key: "memory/user", Title: "User notes", From: fsx.Tilde(path), Option: "user-profile",
				Value: migrate.Memory{User: true, Entries: found}})
		}
	}
	dir := r.candidate("workspace/memory")
	if dir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	slices.Sort(files)
	for _, path := range files {
		if found := entries(path); len(found) > 0 {
			r.add(migrate.Thing{Key: "memory/daily/" + filepath.Base(path), Title: "Daily notes " + strings.TrimSuffix(filepath.Base(path), ".md"),
				From: fsx.Tilde(path), Option: "daily-memory", Value: migrate.Memory{Entries: found}})
		}
	}
}

// people imports an allowFrom list as allowed chat users, noting wildcard access.
func (r *reading) people(app, option string, list any, from string) {
	for _, id := range migrate.Texts(list) {
		if id == "*" {
			r.setup.Left = append(r.setup.Left, "OpenClaw allowed everyone on "+app+"; in icebath, allowlist users individually or open access "+
				"in /settings "+app+".")
			continue
		}
		r.add(migrate.Thing{Key: "person/" + app + "/" + id, Title: "Allowed user " + id + " on " + app, From: from, Option: option,
			Value: migrate.Person{App: app, ID: id}})
	}
}

// messaging imports the Telegram allowlist file and workspace working directory.
func (r *reading) messaging() {
	path := filepath.Join(r.root, "credentials", "telegram-default-allowFrom.json")
	if allowed, err := migrate.ReadJSON(path); err != nil {
		r.setup.Notes = append(r.setup.Notes, err.Error()+"; skipping Telegram allowlist.")
	} else if allowed != nil {
		r.people("telegram", "messaging-settings", allowed["allowFrom"], fsx.Tilde(path)+", allowFrom")
	}
	if r.workspace != "" {
		r.add(migrate.Thing{Key: "setting/" + terminalCwd, Title: "Working directory", From: r.from("agents", "defaults", "workspace"),
			Option: "messaging-settings", Value: migrate.Setting{Key: terminalCwd, Value: r.workspace}})
	}
}

// allowlist imports approved shell command patterns from exec-approvals.json.
func (r *reading) allowlist() {
	path := filepath.Join(r.root, "exec-approvals.json")
	approvals, err := migrate.ReadJSON(path)
	if err != nil {
		r.setup.Notes = append(r.setup.Notes, err.Error()+"; skipping command allowlist.")
		return
	}
	var patterns []string
	for _, agent := range table(approvals, "agents") {
		list, _ := dig(agent, "allowlist").([]any)
		for _, entry := range list {
			if pattern := migrate.Text(dig(entry, "pattern")); pattern != "" && !slices.Contains(patterns, pattern) {
				patterns = append(patterns, pattern)
			}
		}
	}
	slices.Sort(patterns)
	for _, pattern := range patterns {
		r.add(migrate.Thing{Key: "rule/allow/" + pattern, Title: "Run " + pattern + " without asking", From: fsx.Tilde(path) + ", agents",
			Option: "command-allowlist", Value: migrate.Rule{Pattern: pattern}})
	}
}

// skillsOf discovers skill directories containing SKILL.md under root.
func (r *reading) skillsOf(root, option, label string) {
	for _, dir := range migrate.SkillFolders(root, false) {
		name := filepath.Base(dir)
		r.add(migrate.Thing{Key: "skill/" + migrate.Slug(name, "skill"), Title: "Skill " + name + " (" + label + ")", From: fsx.Tilde(dir),
			Option: option, Value: migrate.Skill{Name: name, Folder: dir, Category: category},
			Digest: migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__", ".venv")})
	}
}

// skills imports workspace, managed, user-global, and project skills.
func (r *reading) skills() {
	if dir := r.candidate("workspace/skills"); dir != "" {
		r.skillsOf(dir, "skills", "workspace")
	}
	r.skillsOf(filepath.Join(r.root, "skills"), "shared-skills", "managed")
	r.skillsOf(filepath.Join(r.home, ".agents", "skills"), "shared-skills", "user")
	for _, ws := range []string{"workspace", "workspace.default"} {
		r.skillsOf(filepath.Join(r.root, ws, ".agents", "skills"), "shared-skills", "project")
	}
}

// assets archives workspace TTS voice asset files, skipping virtual environments and generated output.
func (r *reading) assets() {
	dir := r.candidate("workspace/tts")
	if dir == "" {
		return
	}
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if name := entry.Name(); name == ".venv" || name == "generated" || name == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		r.add(migrate.Thing{Key: "file/tts/" + filepath.ToSlash(rel), Title: "Voice file " + filepath.ToSlash(rel), From: fsx.Tilde(path),
			Option: "tts-assets", Value: migrate.File{Name: "tts/" + filepath.ToSlash(rel), Data: data}})
		return nil
	})
}

// field reads a channel setting from top-level fields or accounts.default.
func field(app map[string]any, name string) any {
	if value, ok := app[name]; ok && value != nil {
		return value
	}
	return dig(app, "accounts", "default", name)
}

// variable imports a channel field as an environment variable item if non-empty.
func (r *reading) variable(option, app, name, variable string, secret bool) {
	channel := table(r.settings, "channels", app)
	value := migrate.Text(field(channel, name))
	if value == "" {
		return
	}
	r.add(migrate.Thing{Key: "variable/" + variable, Title: variable, From: r.from("channels", app, name), Option: option, Secret: secret,
		Value: migrate.Variable{Name: variable, Value: value, Secret: secret}})
}

// channels imports tokens and allowlists for Telegram, Discord, Slack, WhatsApp, and Signal.
func (r *reading) channels() {
	r.variable("secret-settings", "telegram", "botToken", "TELEGRAM_BOT_TOKEN", true)
	r.variable("discord-settings", "discord", "token", "DISCORD_BOT_TOKEN", true)
	r.people("discord", "discord-settings", field(table(r.settings, "channels", "discord"), "allowFrom"), r.from("channels", "discord", "allowFrom"))
	r.variable("slack-settings", "slack", "botToken", "SLACK_BOT_TOKEN", true)
	r.variable("slack-settings", "slack", "appToken", "SLACK_APP_TOKEN", true)
	r.people("slack", "slack-settings", field(table(r.settings, "channels", "slack"), "allowFrom"), r.from("channels", "slack", "allowFrom"))
	r.people("whatsapp", "whatsapp-settings", field(table(r.settings, "channels", "whatsapp"), "allowFrom"),
		r.from("channels", "whatsapp", "allowFrom"))
	if len(table(r.settings, "channels", "whatsapp")) > 0 {
		r.setup.Notes = append(r.setup.Notes, "WhatsApp links via QR pairing code rather than a bot token; pair it again on the Chat apps page.")
	}
	r.variable("signal-settings", "signal", "account", "SIGNAL_ACCOUNT", false)
	r.variable("signal-settings", "signal", "httpUrl", "SIGNAL_HTTP_URL", false)
	r.people("signal", "signal-settings", field(table(r.settings, "channels", "signal"), "allowFrom"), r.from("channels", "signal", "allowFrom"))
}

// secret resolves literal secrets or ${NAME}/env secret references against r.env, returning "file" or "exec" for external sources.
func (r *reading) secret(value any) (string, string) {
	switch v := value.(type) {
	case string:
		text := strings.TrimSpace(v)
		if name, ok := strings.CutPrefix(text, "${"); ok && strings.HasSuffix(name, "}") {
			name = strings.TrimSuffix(name, "}")
			return r.env[name], ".env"
		}
		return text, ""
	case map[string]any:
		source := migrate.Text(v["source"])
		if source == "env" {
			id := migrate.Text(v["id"])
			return r.env[id], ".env"
		}
		if source == "file" || source == "exec" {
			return "", source
		}
	}
	return "", ""
}

// Recognized provider API key environment variable names.
var providerVariables = []string{"OPENROUTER_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "DEEPSEEK_API_KEY", "GEMINI_API_KEY", "ZAI_API_KEY",
	"MINIMAX_API_KEY"}

// keys imports provider and TTS API keys from config, .env, env vars, and main agent auth profiles.
func (r *reading) keys() {
	seen := map[string]bool{}
	add := func(name, address, variable, key, from string) {
		if key == "" || seen[name+"\x00"+key] {
			return
		}
		seen[name+"\x00"+key] = true
		r.add(migrate.Thing{Key: "provider/" + migrate.Slug(name, "provider") + "/key", Title: name + " key", From: from,
			Option: "provider-keys", Secret: true, Value: migrate.Provider{Name: name, Address: address, Variable: variable, Key: key}})
	}
	providers := table(r.settings, "models", "providers")
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		provider, _ := providers[name].(map[string]any)
		key, kept := r.secret(provider["apiKey"])
		if key == "" {
			if kept == "file" || kept == "exec" {
				r.setup.Left = append(r.setup.Left, "API key for provider "+name+" uses an OpenClaw "+kept+
					" secret source; configure it on the Providers page.")
			}
			continue
		}
		add(name, migrate.Text(provider["baseUrl"]), "", key, r.from("models", "providers", name, "apiKey"))
	}
	for _, variable := range providerVariables {
		if key := r.env[variable]; key != "" {
			add(strings.ToLower(strings.TrimSuffix(variable, "_API_KEY")), "", variable, key, fsx.Tilde(filepath.Join(r.root, ".env"))+", "+variable)
		}
		for _, place := range [][]string{{"env"}, {"env", "vars"}} {
			if key := migrate.Text(table(r.settings, place...)[variable]); key != "" {
				add(strings.ToLower(strings.TrimSuffix(variable, "_API_KEY")), "", variable, key, r.from(append(place, variable)...))
			}
		}
	}
	path := filepath.Join(r.root, "agents", "main", "agent", "auth-profiles.json")
	if profiles, err := migrate.ReadJSON(path); err == nil && profiles != nil {
		entries := profiles
		if inner := table(profiles, "profiles"); inner != nil {
			entries = inner
		}
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			profile, _ := entries[name].(map[string]any)
			key := migrate.Text(profile["key"])
			if key == "" {
				key = migrate.Text(profile["apiKey"])
			}
			for _, kind := range []string{"openrouter", "openai", "anthropic"} {
				if strings.Contains(strings.ToLower(name), kind) {
					add(kind, "", "", key, fsx.Tilde(path)+", "+name)
					break
				}
			}
		}
	}
	tts := table(r.settings, "messages", "tts")
	if key := migrate.Text(dig(tts, "elevenlabs", "apiKey")); key != "" {
		r.add(migrate.Thing{Key: "variable/ELEVENLABS_API_KEY", Title: "ElevenLabs key", From: r.from("messages", "tts", "elevenlabs", "apiKey"),
			Option: "provider-keys", Secret: true, Value: migrate.Variable{Name: "ELEVENLABS_API_KEY", Value: key, Secret: true}})
	}
	if key := migrate.Text(dig(tts, "openai", "apiKey")); key != "" {
		r.add(migrate.Thing{Key: "variable/VOICE_TOOLS_OPENAI_KEY", Title: "OpenAI voice key", From: r.from("messages", "tts", "openai", "apiKey"),
			Option: "provider-keys", Secret: true, Value: migrate.Variable{Name: "VOICE_TOOLS_OPENAI_KEY", Value: key, Secret: true}})
	}
}

// model imports the default model and resolves any alias from the OpenClaw model catalog.
func (r *reading) model() {
	value := dig(r.settings, "agents", "defaults", "model")
	if primary := dig(value, "primary"); primary != nil {
		value = primary
	}
	name := migrate.Text(value)
	if name == "" {
		return
	}
	catalog := table(r.settings, "agents", "defaults", "models")
	if _, listed := catalog[name]; !listed {
		for id, entry := range catalog {
			if migrate.Text(dig(entry, "alias")) == name || migrate.Text(entry) == name {
				name = id
				break
			}
		}
	}
	provider, model, ok := strings.Cut(name, "/")
	if !ok {
		provider, model = "", name
	}
	r.add(migrate.Thing{Key: "model/default", Title: "Model", From: r.from("agents", "defaults", "model"), Option: "model-config",
		Value: migrate.Model{Provider: provider, Name: model}})
}

// voices imports TTS provider, voice ID, and voice model settings.
func (r *reading) voices() {
	tts := table(r.settings, "messages", "tts")
	if len(tts) == 0 {
		return
	}
	provider := migrate.Text(tts["provider"])
	if provider == "microsoft" {
		provider = "edge"
	}
	if !slices.Contains([]string{"elevenlabs", "openai", "edge"}, provider) {
		return
	}
	from := r.from("messages", "tts", "provider")
	r.add(migrate.Thing{Key: "setting/" + ttsProvider, Title: "Voice provider", From: from, Option: "tts-config",
		Value: migrate.Setting{Key: ttsProvider, Value: provider}})
	block := table(tts, "providers", provider)
	if block == nil {
		block = table(r.settings, "talk", "providers", provider)
	}
	if block == nil {
		block = table(tts, provider)
	}
	if provider == "edge" && block == nil {
		block = table(tts, "microsoft")
	}
	voice := migrate.Text(block["voiceId"])
	if voice == "" {
		voice = migrate.Text(block["voice"])
	}
	if voice == "" {
		voice = migrate.Text(dig(r.settings, "talk", "voiceId"))
	}
	model := migrate.Text(block["modelId"])
	if model == "" {
		model = migrate.Text(block["model"])
	}
	if voice != "" {
		r.add(migrate.Thing{Key: "setting/" + ttsVoice, Title: "Voice", From: from, Option: "tts-config",
			Value: migrate.Setting{Key: ttsVoice, Value: voice}})
	}
	if model != "" {
		r.add(migrate.Thing{Key: "setting/" + ttsModel, Title: "Voice model", From: from, Option: "tts-config",
			Value: migrate.Setting{Key: ttsModel, Value: model}})
	}
}

// keep serializes non-empty settings section value as indented JSON under option.
func (r *reading) keep(option, name, file, title string, value any) {
	if value == nil {
		return
	}
	if table, ok := value.(map[string]any); ok && len(table) == 0 {
		return
	}
	if list, ok := value.([]any); ok && len(list) == 0 {
		return
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return
	}
	r.add(migrate.Thing{Key: "file/" + file, Title: title, From: r.from(name), Option: option, Value: migrate.File{Name: file, Data: data}})
}

// kept archives an unmapped settings section from r.settings[name].
func (r *reading) kept(option, name, file, title string) {
	r.keep(option, name, file, title+" archive", r.settings[name])
}

// keepPath archives a single file or walks a directory, adding each regular file up to 8 MiB.
func (r *reading) keepPath(option, path, under, title string) {
	if fsx.IsFile(path) {
		if data, err := os.ReadFile(path); err == nil {
			r.add(migrate.Thing{Key: "file/" + under, Title: title, From: fsx.Tilde(path), Option: option, Value: migrate.File{Name: under, Data: data}})
		}
		return
	}
	filepath.WalkDir(path, func(file string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "node_modules" || name == ".git" || name == ".venv" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
			return nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(path, file)
		name := under + "/" + filepath.ToSlash(rel)
		r.add(migrate.Thing{Key: "file/" + name, Title: title + ": " + filepath.ToSlash(rel), From: fsx.Tilde(file), Option: option,
			Value: migrate.File{Name: name, Data: data}})
		return nil
	})
}

// archive preserves unmapped workspace documents and reports OpenClaw-only binary/credential files left in place.
func (r *reading) archive() {
	for _, name := range []string{"IDENTITY.md", "TOOLS.md", "HEARTBEAT.md", "BOOTSTRAP.md"} {
		if path := r.file(name); path != "" {
			r.keepPath("archive", path, "archive/"+name, name+" archive")
		}
	}
	for _, rel := range []string{"workspace/.learnings", "workspace/memory"} {
		if path := filepath.Join(r.root, filepath.FromSlash(rel)); fsx.Exists(path) {
			r.keepPath("archive", path, "archive/"+rel, filepath.Base(rel)+" archive")
		}
	}
	r.setup.Left = append(r.setup.Left, "Config and credential files are parsed selectively; raw credential files are never copied verbatim.")
	for _, rel := range []string{"memory/main.sqlite", "credentials", "devices", "identity", "workspace.zip"} {
		if fsx.Exists(filepath.Join(r.root, filepath.FromSlash(rel))) {
			r.setup.Left = append(r.setup.Left, rel+" contains secrets, binary state, or OpenClaw-only data and stays in place.")
		}
	}
}
