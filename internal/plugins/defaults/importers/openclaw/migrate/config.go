package migrate

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	dockerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Settings of icebath OpenClaw's own settings set
const (
	terminalCwd = terminalconfig.Cwd
	ttsProvider = speechconfig.TTSProvider
	ttsVoice    = speechconfig.PluginVoice
	ttsModel    = speechconfig.PluginModel
)

// Its MCP servers, with the tools each gave and its time limits
func (r *reading) servers() {
	servers := table(r.settings, "mcp", "servers")
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		entry, _ := servers[name].(map[string]any)
		server, ok := migrate.ServerOf(name, entry)
		if !ok {
			r.setup.Left = append(r.setup.Left, "The MCP server "+name+" has neither a command nor an address.")
			continue
		}
		if seconds, ok := migrate.Number(entry["connectTimeout"]); ok && seconds > 0 {
			server.Connect = seconds
		}
		server.Include = migrate.Texts(dig(entry, "tools", "include"))
		server.Exclude = migrate.Texts(dig(entry, "tools", "exclude"))
		if len(table(entry, "sampling")) > 0 {
			r.setup.Left = append(r.setup.Left, "How the MCP server "+name+" may ask the model itself, which you set on its page.")
		}
		r.add(migrate.ServerThing(server, r.from("mcp", "servers", name), "mcp-servers"))
	}
}

// Keeps its plugins and the extensions it installed for the user. The keys of plugins have no place here
func (r *reading) plugins() {
	r.keep("plugins-config", "plugins", "plugins-config.json", "Plugins configuration, kept for you", r.settings["plugins"])
	if dir := filepath.Join(r.root, "extensions"); fsx.IsDir(dir) {
		r.keepPath("plugins-config", dir, "extensions", "Extension")
	}
	for name, raw := range table(r.settings, "plugins", "entries") {
		if migrate.Text(dig(raw, "apiKey")) != "" {
			r.setup.Left = append(r.setup.Left, "The key of its plugin "+name+", which no part of icebath reads.")
		}
	}
}

// A time given in milliseconds since 1970, as RFC 3339 writes it
func unixMilli(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// Reads the schedule of a job of OpenClaw as a scheduled job takes it: its cron expression, every so many milliseconds, or once at a time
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

// The jobs of its cron store as scheduled jobs, paused so they do not run twice, with its cron settings and store kept for the user
func (r *reading) cron() {
	r.keep("cron-jobs", "cron", "cron-config.json", "Cron configuration, kept for you", r.settings["cron"])
	store := filepath.Join(r.root, "cron")
	if !fsx.IsDir(store) {
		return
	}
	path := filepath.Join(store, "jobs.json")
	jobs, err := migrate.ReadJSON(path)
	if err != nil {
		r.setup.Notes = append(r.setup.Notes, err.Error()+", so its jobs are kept for you as they are.")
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
		r.keepPath("cron-jobs", store, "cron-store", "Cron store, kept for you")
	}
	if read > 0 {
		r.setup.Notes = append(r.setup.Notes, "Its jobs come paused, so they do not run twice while OpenClaw still runs them. Resume each on "+
			"the Scheduled jobs page once OpenClaw is off.")
	}
}

// Keeps its hooks and the hooks of its workspace for the user
func (r *reading) hooks() {
	r.keep("hooks-config", "hooks", "hooks-config.json", "Hooks configuration, kept for you", r.settings["hooks"])
	for _, ws := range []string{"workspace", "workspace.default"} {
		if dir := filepath.Join(r.root, ws, "hooks"); fsx.IsDir(dir) {
			r.keepPath("hooks-config", dir, "workspace-hooks", "Workspace hook")
			break
		}
	}
}

// What chats are shown of the tools a reply runs, by the words of OpenClaw's verbose default
var progress = map[string]string{"off": gatewayconfig.ProgressOff, "false": gatewayconfig.ProgressOff, "on": gatewayconfig.ProgressAll,
	"true": gatewayconfig.ProgressAll, "full": gatewayconfig.ProgressVerbose}

// compression is the helper task that summarizes long sessions.
const compression = "compression"

// compactor reads the model OpenClaw summarized long sessions with as the helper model of compression, on the provider its name gives,
// otherwise on the agent's provider. The name is resolved against that provider's own listing when the model lands.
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

// How hard its agents thought, by the words OpenClaw takes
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

// The defaults of its agents: how hard they thought, how long a reply could take, compaction, the user's time zone, the pause before
// files, the time limit of commands and the Docker sandbox. Its list of agents and their routing kept for the user
func (r *reading) agent() {
	defaults := table(r.settings, "agents", "defaults")
	model := migrate.Model{Effort: effort(migrate.Text(defaults["thinkingDefault"]))}
	if seconds, ok := migrate.Number(defaults["timeoutSeconds"]); ok && seconds > 0 {
		model.Seconds = int(seconds)
	}
	if model.Effort != "" || model.Seconds > 0 {
		r.add(migrate.Thing{Key: "model/defaults", Title: "How the agent answers", From: r.from("agents", "defaults"), Option: "agent-config",
			Value: model})
	}
	if compaction := table(defaults, "compaction"); len(compaction) > 0 {
		r.add(migrate.Thing{Key: "setting/" + contextsconfig.Enabled, Title: "Compression of long sessions",
			From: r.from("agents", "defaults", "compaction"), Option: "agent-config",
			Value: migrate.Setting{Key: contextsconfig.Enabled, Value: migrate.Text(compaction["mode"]) != "off"}})
		r.compactor(migrate.Text(compaction["model"]))
	}
	if verbose, ok := progress[strings.ToLower(migrate.Text(defaults["verboseDefault"]))]; ok {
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
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Backend, Title: "Where commands run", From: r.from("agents", "defaults", "sandbox"),
			Option: "agent-config", Value: migrate.Setting{Key: terminalconfig.Backend, Value: "docker"}})
		if image := migrate.Text(dig(sandbox, "docker", "image")); image != "" {
			r.add(migrate.Thing{Key: "setting/" + dockerconfig.Image, Title: "Image commands run in", From: r.from("agents", "defaults", "sandbox",
				"docker", "image"), Option: "agent-config", Value: migrate.Setting{Key: dockerconfig.Image, Value: image}})
		}
	}
	r.keep("agent-config", "agents.list", "agents-list.json", "Its other agents, kept for you", dig(r.settings, "agents", "list"))
	r.keep("agent-config", "bindings", "bindings.json", "How it routed chats to its agents, kept for you", r.settings["bindings"])
}

// pacing takes its human delay as the pause before each file of a reply: the mode where icebath has it, and the shortest and longest
// pause of the custom mode
func (r *reading) pacing(delay map[string]any) {
	if len(delay) == 0 {
		return
	}
	switch mode := strings.ToLower(migrate.Text(delay["mode"])); mode {
	case gatewayconfig.DelayOff, gatewayconfig.DelayNatural, gatewayconfig.DelayCustom:
		r.add(migrate.Thing{Key: "setting/" + gatewayconfig.HumanDelayMode, Title: "Pause before files of a reply",
			From: r.from("agents", "defaults", "humanDelay", "mode"), Option: "agent-config",
			Value: migrate.Setting{Key: gatewayconfig.HumanDelayMode, Value: mode}})
	case "":
	default:
		r.setup.Left = append(r.setup.Left, "Its human delay mode "+mode+", which icebath does not have. Pacing here is off, natural or custom.")
	}
	for _, bound := range []struct{ field, key, title string }{
		{"minMs", gatewayconfig.HumanDelayMin, "Shortest pause before a file"},
		{"maxMs", gatewayconfig.HumanDelayMax, "Longest pause before a file"},
	} {
		if ms, ok := migrate.Number(delay[bound.field]); ok {
			r.add(migrate.Thing{Key: "setting/" + bound.key, Title: bound.title, From: r.from("agents", "defaults", "humanDelay", bound.field),
				Option: "agent-config", Value: migrate.Setting{Key: bound.key, Value: migrate.Text(ms) + "ms"}})
		}
	}
}

// Keeps the settings of its gateway for the user. Its token stays with it
func (r *reading) gateway() {
	r.kept("gateway-config", "gateway", "gateway-config.json", "Gateway configuration")
	if migrate.Text(dig(r.settings, "gateway", "auth", "token")) != "" {
		r.setup.Left = append(r.setup.Left, "The token of its gateway, which icebath's server does not take: it has a key of its own on the "+
			"Server page.")
	}
}

// What of its sessions has no place here: timers that reset them, and its advanced settings, kept for the user
func (r *reading) session() {
	session := table(r.settings, "session")
	if session == nil {
		return
	}
	for _, key := range []string{"reset", "resetTriggers", "reset_triggers"} {
		if session[key] != nil {
			r.setup.Left = append(r.setup.Left, "Its timers that reset sessions when idle or daily: sessions here go on until you start another.")
			break
		}
	}
	advanced := map[string]any{}
	for _, key := range []string{"identityLinks", "threadBindings", "maintenance", "scope", "sendPolicy"} {
		if value, ok := session[key]; ok && value != nil {
			advanced[key] = value
		}
	}
	r.keep("session-config", "session", "session-config.json", "Advanced session settings, kept for you", advanced)
}

// Takes its providers of its own, at the addresses it gave, as providers here. Their keys come with provider keys. Its catalog of models
// kept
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
	r.keep("full-providers", "agents.defaults.models", "model-aliases.json", "Its catalog of models, kept for you",
		dig(r.settings, "agents", "defaults", "models"))
}

// Reads the objects of a list value, anything else in it left out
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

// Chat apps beyond the four of messaging: Matrix, Mattermost, IRC, Google Chat and BlueBubbles, their variables and the people let in;
// whether Discord waits to be named. What has no place here kept for the user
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
			r.setup.Left = append(r.setup.Left, "IRC channels beyond the first, as icebath joins one: "+strings.Join(first[1:], ", ")+".")
		}
	}
	for _, app := range []string{"msteams", "nostr", "twitch", "imessage"} {
		if len(table(channels, app)) > 0 {
			r.setup.Left = append(r.setup.Left, "Its "+app+" channel, set up again on the Chat apps page where icebath has the app.")
		}
	}
	if discord := table(channels, "discord"); discord != nil {
		if mention, ok := discord["requireMention"].(bool); ok {
			key := accessconfig.Of("discord", accessconfig.RequireMention)
			r.add(migrate.Thing{Key: "setting/" + key, Title: "Discord answers only when named", From: r.from("channels", "discord", "requireMention"),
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
	r.keep("deep-channels", "channels", "channels-deep-config.json", "Advanced settings of its chat apps, kept for you", advanced)
}

// Takes the browser it attached to. Its other settings of the browser kept for the user
func (r *reading) browser() {
	browser := table(r.settings, "browser")
	if address := migrate.Text(browser["cdpUrl"]); address != "" {
		r.add(migrate.Thing{Key: "setting/" + browserconfig.CDPURL, Title: "Browser to attach to", From: r.from("browser", "cdpUrl"),
			Option: "browser-config", Value: migrate.Setting{Key: browserconfig.CDPURL, Value: address}})
	}
	advanced := map[string]any{}
	for key, value := range browser {
		if key != "cdpUrl" && value != nil {
			advanced[key] = value
		}
	}
	r.keep("browser-config", "browser", "browser-config.json", "Browser settings, kept for you", advanced)
}

// The time limit of its commands and the key of its web search. Its tools settings kept for the user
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
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Timeout, Title: "Time a command may take", From: r.from("tools", "exec", "timeoutSec"),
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
		r.add(migrate.Thing{Key: "variable/BRAVE_SEARCH_API_KEY", Title: "Brave Search key", From: r.from("tools", "web", "search", "brave", "apiKey"),
			Option: "tools-config", Secret: true, Value: migrate.Variable{Name: "BRAVE_SEARCH_API_KEY", Value: key, Secret: true}})
	}
	r.keep("tools-config", "tools", "tools-config.json", "Tools settings, kept for you", tools)
}

// How it asked before risky commands, as the approval mode here. Its rules kept for the user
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
		r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Asking before risky commands", From: r.from("approvals", "mode"),
			Option: "approvals-config", Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
	}
	if len(approvals) > 1 {
		r.keep("approvals-config", "approvals", "approvals-config.json", "Approval rules, kept for you", approvals)
	}
}

// Keeps its logging and diagnostics together for the user
func (r *reading) logging() {
	combined := map[string]any{}
	for _, key := range []string{"logging", "diagnostics"} {
		if value, ok := r.settings[key]; ok && value != nil {
			combined[key] = value
		}
	}
	r.keep("logging-config", "logging", "logging-diagnostics-config.json", "Logging and diagnostics, kept for you", combined)
}

// Its conversations, as the importer of its sessions reads them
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
