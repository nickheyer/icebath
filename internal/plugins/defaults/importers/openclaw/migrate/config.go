package migrate

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// icebath setting keys mapped from OpenClaw configuration.
const (
	terminalCwd = terminalconfig.Cwd
	ttsProvider = speechconfig.TTSProvider
	ttsVoice    = speechconfig.PluginVoice
	ttsModel    = speechconfig.PluginModel
)

// servers imports configured OpenClaw MCP servers with timeouts and tool filters.
func (r *reading) servers() {
	servers := table(r.settings, "mcp", "servers")
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		entry, _ := servers[name].(map[string]any)
		server, ok := migrate.ServerOf(name, entry)
		if !ok {
			r.setup.Left = append(r.setup.Left, "MCP server "+name+" is missing both a command and a URL.")
			continue
		}
		if seconds, ok := migrate.Number(entry["connectTimeout"]); ok && seconds > 0 {
			server.Connect = seconds
		}
		server.Include = migrate.Texts(dig(entry, "tools", "include"))
		server.Exclude = migrate.Texts(dig(entry, "tools", "exclude"))
		if len(table(entry, "sampling")) > 0 {
			r.setup.Left = append(r.setup.Left, "Sampling configuration for MCP server "+name+" must be set again with /settings tools.mcp.servers.")
		}
		r.add(migrate.ServerThing(server, r.from("mcp", "servers", name), "mcp-servers"))
	}
}

// plugins archives OpenClaw plugins config and extensions, noting unused plugin API keys.
func (r *reading) plugins() {
	r.keep("plugins-config", "plugins", "plugins-config.json", "Plugins configuration archive", r.settings["plugins"])
	if dir := filepath.Join(r.root, "extensions"); fsx.IsDir(dir) {
		r.keepPath("plugins-config", dir, "extensions", "Extension")
	}
	for name, raw := range table(r.settings, "plugins", "entries") {
		if migrate.Text(dig(raw, "apiKey")) != "" {
			r.setup.Left = append(r.setup.Left, "API key for plugin "+name+" is unused in icebath.")
		}
	}
}

// unixMilli formats a Unix millisecond timestamp as UTC RFC3339.
func unixMilli(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// schedule translates an OpenClaw job schedule object into an icebath schedule expression and timezone.
func schedule(value map[string]any) (string, string) {
	switch migrate.Text(value["kind"]) {
	case "cron":
		return migrate.Text(value["expr"]), migrate.Text(value["tz"])
	case "every":
		if ms, ok := migrate.Number(value["everyMs"]); ok && ms >= 60000 {
			return fmt.Sprintf("every %dm", int64(ms)/60000), ""
		}
	case "at":
		if at := migrate.Text(value["at"]); at != "" {
			return at, ""
		}
		if ms, ok := migrate.Number(value["atMs"]); ok && ms > 0 {
			return unixMilli(int64(ms)), ""
		}
	}
	return "", ""
}

// cron imports OpenClaw scheduled jobs in a paused state and archives the cron store.
func (r *reading) cron() {
	r.keep("cron-jobs", "cron", "cron-config.json", "Cron configuration archive", r.settings["cron"])
	store := filepath.Join(r.root, "cron")
	if !fsx.IsDir(store) {
		return
	}
	path := filepath.Join(store, "jobs.json")
	jobs, err := migrate.ReadJSON(path)
	if err != nil {
		r.setup.Notes = append(r.setup.Notes, err.Error()+"; archiving raw cron jobs instead.")
	}
	list, _ := jobs["jobs"].([]any)
	read := 0
	for _, raw := range list {
		job, _ := raw.(map[string]any)
		name := migrate.Text(job["name"])
		if name == "" {
			name = migrate.Text(job["id"])
		}
		payload := table(job, "payload")
		prompt := migrate.Text(payload["message"])
		if prompt == "" {
			prompt = migrate.Text(payload["text"])
		}
		when, zone := schedule(table(job, "schedule"))
		if name == "" || prompt == "" || when == "" {
			continue
		}
		read++
		r.add(migrate.Thing{Key: "job/" + migrate.Slug(name, "job"), Title: "Job " + name, From: fsx.Tilde(path) + ", " + name, Option: "cron-jobs",
			Value: migrate.Job{Name: name, Prompt: rebrand(prompt), Schedule: when, Zone: zone, Paused: true}})
	}
	if read < len(list) || len(list) == 0 {
		r.keepPath("cron-jobs", store, "cron-store", "Cron store archive")
	}
	if read > 0 {
		r.setup.Notes = append(r.setup.Notes, "Imported jobs are paused to prevent duplicate runs while OpenClaw is active. Resume each with "+
			"/cron resume <job> after stopping OpenClaw.")
	}
}

// hooks archives OpenClaw hooks config and workspace hooks directories.
func (r *reading) hooks() {
	r.keep("hooks-config", "hooks", "hooks-config.json", "Hooks configuration archive", r.settings["hooks"])
	for _, ws := range []string{"workspace", "workspace.default"} {
		if dir := filepath.Join(r.root, ws, "hooks"); fsx.IsDir(dir) {
			r.keepPath("hooks-config", dir, "workspace-hooks", "Workspace hook")
			break
		}
	}
}

// Maps OpenClaw verboseDefault settings to gateway progress modes, built on first use.
var progress = sync.OnceValue(func() map[string]string {
	return map[string]string{"off": gatewayconfig.ProgressOff, "false": gatewayconfig.ProgressOff, "on": gatewayconfig.ProgressAll,
		"true": gatewayconfig.ProgressAll, "full": gatewayconfig.ProgressVerbose}
})

// Helper model task identifier for long session summarization.
const compression = "compression"

// compactor imports OpenClaw's compaction model as the helper model for session compression.
func (r *reading) compactor(model string) {
	if model == "" {
		return
	}
	provider, name, ok := strings.Cut(model, "/")
	if !ok {
		provider, name = "", model
	}
	r.add(migrate.Thing{Key: "model/" + compression, Title: "Long session summary model", From: r.from("agents", "defaults", "compaction", "model"),
		Option: "agent-config", Value: migrate.Model{Provider: provider, Name: name, Task: compression}})
}

// effort maps OpenClaw thinkingDefault values to icebath reasoning effort levels.
func effort(thinking string) string {
	switch thinking {
	case "always", "high", "xhigh":
		return "high"
	case "auto", "medium", "adaptive":
		return "medium"
	case "off", "low", "none", "minimal":
		return "low"
	}
	return ""
}

// agent imports OpenClaw agent defaults (thinking, timeout, compaction, verbosity, timezone, pacing, sandbox) and archives agent routing.
func (r *reading) agent() {
	defaults := table(r.settings, "agents", "defaults")
	model := migrate.Model{Effort: effort(migrate.Text(defaults["thinkingDefault"]))}
	if seconds, ok := migrate.Number(defaults["timeoutSeconds"]); ok && seconds > 0 {
		model.Seconds = int(seconds)
	}
	if model.Effort != "" || model.Seconds > 0 {
		r.add(migrate.Thing{Key: "model/defaults", Title: "Agent defaults", From: r.from("agents", "defaults"), Option: "agent-config",
			Value: model})
	}
	if compaction := table(defaults, "compaction"); len(compaction) > 0 {
		r.add(migrate.Thing{Key: "setting/" + contextsconfig.Enabled, Title: "Session compression",
			From: r.from("agents", "defaults", "compaction"), Option: "agent-config",
			Value: migrate.Setting{Key: contextsconfig.Enabled, Value: migrate.Text(compaction["mode"]) != "off"}})
		r.compactor(migrate.Text(compaction["model"]))
	}
	if verbose, ok := progress()[strings.ToLower(migrate.Text(defaults["verboseDefault"]))]; ok {
		var apps []string
		for app := range table(r.settings, "channels") {
			apps = append(apps, app)
		}
		slices.Sort(apps)
		for _, app := range apps {
			key := gatewayconfig.Progress(app)
			r.add(migrate.Thing{Key: "setting/" + key, Title: "Tool progress on " + app, From: r.from("agents", "defaults", "verboseDefault"),
				Option: "agent-config", Value: migrate.Setting{Key: key, Value: verbose}})
		}
	}
	if zone := migrate.Text(defaults["userTimezone"]); zone != "" {
		r.add(migrate.Thing{Key: "setting/" + config.Timezone, Title: "Time zone", From: r.from("agents", "defaults", "userTimezone"),
			Option: "agent-config", Value: migrate.Setting{Key: config.Timezone, Value: zone}})
	}
	r.pacing(table(defaults, "humanDelay"))
	if sandbox := table(defaults, "sandbox"); migrate.Text(sandbox["backend"]) == "docker" {
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Backend, Title: "Terminal backend", From: r.from("agents", "defaults", "sandbox"),
			Option: "agent-config", Value: migrate.Setting{Key: terminalconfig.Backend, Value: "docker"}})
		if image := migrate.Text(dig(sandbox, "docker", "image")); image != "" {
			r.add(migrate.Thing{Key: "setting/" + dockerconfig.Image, Title: "Docker image", From: r.from("agents", "defaults", "sandbox",
				"docker", "image"), Option: "agent-config", Value: migrate.Setting{Key: dockerconfig.Image, Value: image}})
		}
	}
	r.keep("agent-config", "agents.list", "agents-list.json", "Additional agents archive", dig(r.settings, "agents", "list"))
	r.keep("agent-config", "bindings", "bindings.json", "Agent routing bindings archive", r.settings["bindings"])
}

// pacing imports OpenClaw humanDelay mode and min/max delay bounds.
func (r *reading) pacing(delay map[string]any) {
	if len(delay) == 0 {
		return
	}
	switch mode := strings.ToLower(migrate.Text(delay["mode"])); mode {
	case gatewayconfig.DelayOff, gatewayconfig.DelayNatural, gatewayconfig.DelayCustom:
		r.add(migrate.Thing{Key: "setting/" + gatewayconfig.HumanDelayMode, Title: "Human delay mode",
			From: r.from("agents", "defaults", "humanDelay", "mode"), Option: "agent-config",
			Value: migrate.Setting{Key: gatewayconfig.HumanDelayMode, Value: mode}})
	case "":
	default:
		r.setup.Left = append(r.setup.Left, "Human delay mode "+mode+" is not supported; icebath supports off, natural, or custom.")
	}
	for _, bound := range []struct{ field, key, title string }{
		{"minMs", gatewayconfig.HumanDelayMin, "Minimum human delay"},
		{"maxMs", gatewayconfig.HumanDelayMax, "Maximum human delay"},
	} {
		if ms, ok := migrate.Number(delay[bound.field]); ok {
			r.add(migrate.Thing{Key: "setting/" + bound.key, Title: bound.title, From: r.from("agents", "defaults", "humanDelay", bound.field),
				Option: "agent-config", Value: migrate.Setting{Key: bound.key, Value: migrate.Text(ms) + "ms"}})
		}
	}
}

// gateway archives gateway config and notes that gateway auth tokens are not imported.
func (r *reading) gateway() {
	r.kept("gateway-config", "gateway", "gateway-config.json", "Gateway configuration")
	if migrate.Text(dig(r.settings, "gateway", "auth", "token")) != "" {
		r.setup.Left = append(r.setup.Left, "OpenClaw gateway auth token is not imported. icebath uses its own server password, which /server "+
			"shows.")
	}
}

// session notes unsupported session reset timers and archives advanced session config fields.
func (r *reading) session() {
	session := table(r.settings, "session")
	if session == nil {
		return
	}
	for _, key := range []string{"reset", "resetTriggers", "reset_triggers"} {
		if session[key] != nil {
			r.setup.Left = append(r.setup.Left, "Session idle/daily reset timers are not imported; icebath sessions persist until you start a new one.")
			break
		}
	}
	advanced := map[string]any{}
	for _, key := range []string{"identityLinks", "threadBindings", "maintenance", "scope", "sendPolicy"} {
		if value, ok := session[key]; ok && value != nil {
			advanced[key] = value
		}
	}
	r.keep("session-config", "session", "session-config.json", "Advanced session settings archive", advanced)
}

// providers imports custom OpenClaw model providers and archives model aliases.
func (r *reading) providers() {
	known := []string{"openrouter", "openai", "anthropic", "deepseek", "google", "groq"}
	providers := table(r.settings, "models", "providers")
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		provider, _ := providers[name].(map[string]any)
		address := migrate.Text(provider["baseUrl"])
		if address == "" || slices.Contains(known, strings.ToLower(name)) {
			continue
		}
		api := migrate.Text(provider["apiType"])
		if api == "" {
			api = migrate.Text(provider["api"])
		}
		if api == "" {
			api = migrate.Text(provider["type"])
		}
		var models []string
		for _, model := range objects(provider["models"]) {
			if id := migrate.Text(model["id"]); id != "" {
				models = append(models, id)
			}
		}
		r.add(migrate.Thing{Key: "provider/" + migrate.Slug(name, "provider"), Title: "Provider " + name, From: r.from("models", "providers", name),
			Option: "full-providers", Value: migrate.Provider{Name: name, Title: name, Address: address, API: api, Models: models}})
	}
	r.keep("full-providers", "agents.defaults.models", "model-aliases.json", "Model aliases archive",
		dig(r.settings, "agents", "defaults", "models"))
}

// objects extracts map elements from a JSON slice value, skipping non-object entries.
func objects(value any) []map[string]any {
	list, _ := value.([]any)
	var out []map[string]any
	for _, item := range list {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

// deep imports additional chat channels (Matrix, Mattermost, IRC, Google Chat, BlueBubbles), Discord mention gating, and archives extra fields.
func (r *reading) deep() {
	channels := table(r.settings, "channels")
	if channels == nil {
		return
	}
	type setting struct {
		field, variable string
		secret          bool
	}
	apps := []struct {
		name     string
		settings []setting
		people   bool
	}{
		{"matrix", []setting{{"accessToken", "MATRIX_ACCESS_TOKEN", true}, {"homeserverUrl", "MATRIX_HOMESERVER", false},
			{"userId", "MATRIX_USER_ID", false}, {"password", "MATRIX_PASSWORD", true}}, true},
		{"mattermost", []setting{{"botToken", "MATTERMOST_TOKEN", true}, {"url", "MATTERMOST_URL", false}}, true},
		{"irc", []setting{{"server", "IRC_SERVER", false}, {"nick", "IRC_NICKNAME", false}}, false},
		{"googlechat", []setting{{"serviceAccountKeyPath", "GOOGLE_CHAT_SERVICE_ACCOUNT_JSON", false}}, false},
		{"bluebubbles", []setting{{"server", "BLUEBUBBLES_SERVER_URL", false}, {"password", "BLUEBUBBLES_PASSWORD", true}}, false},
	}
	for _, app := range apps {
		for _, s := range app.settings {
			r.variable("deep-channels", app.name, s.field, s.variable, s.secret)
		}
		if app.people {
			r.people(app.name, "deep-channels", field(table(channels, app.name), "allowFrom"), r.from("channels", app.name, "allowFrom"))
		}
	}
	if first := migrate.Texts(field(table(channels, "irc"), "channels")); len(first) > 0 {
		r.add(migrate.Thing{Key: "variable/IRC_CHANNEL", Title: "IRC_CHANNEL", From: r.from("channels", "irc", "channels"), Option: "deep-channels",
			Value: migrate.Variable{Name: "IRC_CHANNEL", Value: first[0]}})
		if len(first) > 1 {
			r.setup.Left = append(r.setup.Left, "Additional IRC channels skipped (icebath joins one channel): "+strings.Join(first[1:], ", ")+".")
		}
	}
	for _, app := range []string{"msteams", "nostr", "twitch", "imessage"} {
		if len(table(channels, app)) > 0 {
			r.setup.Left = append(r.setup.Left, "Configure the "+app+" integration again with /chatapps.")
		}
	}
	if discord := table(channels, "discord"); discord != nil {
		if mention, ok := discord["requireMention"].(bool); ok {
			key := accessconfig.Of("discord", accessconfig.RequireMention)
			r.add(migrate.Thing{Key: "setting/" + key, Title: "Discord require mention", From: r.from("channels", "discord", "requireMention"),
				Option: "deep-channels", Value: migrate.Setting{Key: key, Value: mention}})
		}
	}
	advanced := map[string]any{}
	for name, raw := range channels {
		inner, _ := raw.(map[string]any)
		kept := map[string]any{}
		for key, value := range inner {
			if !slices.Contains([]string{"botToken", "appToken", "token", "accessToken", "password", "allowFrom", "enabled", "requireMention"}, key) &&
				value != nil {
				kept[key] = value
			}
		}
		if len(kept) > 0 {
			advanced[name] = kept
		}
	}
	r.keep("deep-channels", "channels", "channels-deep-config.json", "Advanced chat app settings archive", advanced)
}

// browser imports the remote CDP URL and archives remaining browser configuration.
func (r *reading) browser() {
	browser := table(r.settings, "browser")
	if address := migrate.Text(browser["cdpUrl"]); address != "" {
		r.add(migrate.Thing{Key: "setting/" + browserconfig.CDPURL, Title: "Browser CDP URL", From: r.from("browser", "cdpUrl"),
			Option: "browser-config", Value: migrate.Setting{Key: browserconfig.CDPURL, Value: address}})
	}
	advanced := map[string]any{}
	for key, value := range browser {
		if key != "cdpUrl" && value != nil {
			advanced[key] = value
		}
	}
	r.keep("browser-config", "browser", "browser-config.json", "Browser settings archive", advanced)
}

// tools imports command execution timeout and Brave Search API key, and archives tools config.
func (r *reading) tools() {
	tools := table(r.settings, "tools")
	if tools == nil {
		return
	}
	exec := table(tools, "exec")
	seconds, ok := migrate.Number(exec["timeoutSec"])
	if !ok {
		seconds, ok = migrate.Number(exec["timeout"])
	}
	if ok && seconds > 0 {
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Timeout, Title: "Command timeout", From: r.from("tools", "exec", "timeoutSec"),
			Option: "tools-config", Value: migrate.Setting{Key: terminalconfig.Timeout, Value: int(seconds)}})
	}
	web := table(tools, "web")
	if web == nil {
		web = table(tools, "webSearch")
	}
	search := table(web, "search")
	if search == nil {
		search = web
	}
	key := migrate.Text(dig(search, "brave", "apiKey"))
	if key == "" {
		key = migrate.Text(search["braveApiKey"])
	}
	if key == "" {
		key = migrate.Text(web["braveApiKey"])
	}
	if key != "" {
		r.add(migrate.Thing{Key: "variable/BRAVE_SEARCH_API_KEY", Title: "Brave Search API key", From: r.from("tools", "web", "search", "brave", "apiKey"),
			Option: "tools-config", Secret: true, Value: migrate.Variable{Name: "BRAVE_SEARCH_API_KEY", Value: key, Secret: true}})
	}
	r.keep("tools-config", "tools", "tools-config.json", "Tools settings archive", tools)
}

// approvals maps OpenClaw approval mode and archives remaining approval rules.
func (r *reading) approvals() {
	approvals := table(r.settings, "approvals")
	if approvals == nil {
		return
	}
	mode := migrate.Text(dig(approvals, "exec", "mode"))
	if mode == "" {
		mode = migrate.Text(approvals["mode"])
	}
	if mode == "" {
		mode = migrate.Text(approvals["defaultMode"])
	}
	if mode != "" {
		mapped := map[string]string{"auto": approvalsconfig.Off, "always": approvalsconfig.Manual, "smart": approvalsconfig.Smart,
			"manual": approvalsconfig.Manual}[mode]
		if mapped == "" {
			mapped = approvalsconfig.Manual
		}
		r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Approval mode", From: r.from("approvals", "mode"),
			Option: "approvals-config", Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
	}
	if len(approvals) > 1 {
		r.keep("approvals-config", "approvals", "approvals-config.json", "Approval rules archive", approvals)
	}
}

// logging archives logging and diagnostics configuration sections.
func (r *reading) logging() {
	combined := map[string]any{}
	for _, key := range []string{"logging", "diagnostics"} {
		if value, ok := r.settings[key]; ok && value != nil {
			combined[key] = value
		}
	}
	r.keep("logging-config", "logging", "logging-diagnostics-config.json", "Logging and diagnostics archive", combined)
}

// sessions discovers OpenClaw agent JSONL transcripts for session import.
func (r *reading) sessions() {
	root := filepath.Join(r.root, "agents")
	paths, _ := filepath.Glob(filepath.Join(root, "*", "sessions", "*.jsonl"))
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	r.add(migrate.Thing{Key: "sessions/openclaw", Title: "Sessions", From: fsx.Tilde(root), Option: "sessions",
		Value: migrate.Sessions{Importer: "openclaw", Paths: paths}, Digest: migrate.Stamps(paths)})
}
