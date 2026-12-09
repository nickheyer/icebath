package migrate

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Your instructions of every session and your rules, as the agent's notes. A rule that holds for some files alone said so
func (r *reading) memory() {
	path := filepath.Join(r.root, "CLAUDE.md")
	if text, err := migrate.ReadText(path); err == nil {
		if entries := migrate.Entries(text); len(entries) > 0 {
			r.add(migrate.Thing{Key: "memory/claude-md", Title: "Your CLAUDE.md", From: fsx.Tilde(path), Option: optMemory,
				Value: migrate.Memory{Entries: entries}})
		}
	}
	rules := filepath.Join(r.root, "rules")
	var files []string
	filepath.WalkDir(rules, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return nil
	})
	slices.Sort(files)
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		fields, body := migrate.Frontmatter(text)
		entries := migrate.Entries(body)
		if len(entries) == 0 {
			continue
		}
		rel, _ := filepath.Rel(rules, path)
		thing := migrate.Thing{Key: "memory/rules/" + filepath.ToSlash(rel), Title: "Rule " + filepath.ToSlash(rel), From: fsx.Tilde(path),
			Option: optMemory, Value: migrate.Memory{Entries: entries}}
		if paths := migrate.Texts(fields["paths"]); len(paths) > 0 {
			thing.Note = "Claude Code kept it for " + strings.Join(paths, ", ") + " alone; here the agent keeps it in mind always."
		}
		r.add(thing)
	}
	// The instructions of each project stay with it, where the agent reads them as it works there
	var projects []string
	for _, project := range slices.Sorted(maps.Keys(migrate.Table(r.state, "projects"))) {
		if fsx.IsFile(filepath.Join(project, "CLAUDE.md")) || fsx.IsFile(filepath.Join(project, ".claude", "CLAUDE.md")) {
			projects = append(projects, fsx.Tilde(project))
		}
	}
	if len(projects) > 0 {
		r.note("CLAUDE.md files stay in their projects, where the agent reads them: " + strings.Join(projects, ", ") + ".")
	}
}

// Name of the provider of an endpoint of its own the settings send Claude Code to
const endpoint = "claude-code-endpoint"

// The variables of its settings
func (r *reading) env() map[string]string {
	return migrate.Strings(r.settings["env"])
}

// provider returns the provider for Claude Code's model: Bedrock or Vertex when its settings turn them on, its own endpoint when the
// settings set a base URL, otherwise Anthropic.
func (r *reading) provider() string {
	env := r.env()
	switch {
	case migrate.Truth(env["CLAUDE_CODE_USE_BEDROCK"]):
		return "bedrock"
	case migrate.Truth(env["CLAUDE_CODE_USE_VERTEX"]):
		return "vertex"
	case strings.TrimSpace(env["ANTHROPIC_BASE_URL"]) != "":
		return endpoint
	}
	return "anthropic"
}

// windowOption is the suffix that Claude Code adds after a model name to request the model's larger context window. It is a Claude Code
// option, not part of the name.
const windowOption = "[1m]"

// model reads Claude Code's model name unchanged from its settings, and its thinking effort: the thinking budget, otherwise thinking enabled
// for every reply. The name is resolved against the provider's own listing when the model lands. The word default means the account's plan
// picks the model, so no model is read.
func (r *reading) model() {
	env := r.env()
	name, from := migrate.Text(r.settings["model"]), r.from("model")
	if name == "" {
		name, from = strings.TrimSpace(env["ANTHROPIC_MODEL"]), r.from("env", "ANTHROPIC_MODEL")
	}
	name = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(name), windowOption))
	if strings.EqualFold(name, "default") {
		name = ""
	}
	effort := ""
	if tokens, ok := migrate.Number(env["MAX_THINKING_TOKENS"]); ok && tokens > 0 {
		switch {
		case tokens >= 16000:
			effort = "high"
		case tokens >= 4000:
			effort = "medium"
		default:
			effort = "low"
		}
	} else if migrate.Truth(r.settings["alwaysThinkingEnabled"]) {
		effort = "medium"
	}
	// The endpoint comes before the model that goes through it, and before its key, which lands as its account
	if address := strings.TrimSpace(env["ANTHROPIC_BASE_URL"]); address != "" && r.provider() == endpoint {
		r.add(migrate.Thing{Key: "provider/" + endpoint, Title: "Endpoint of Claude Code", From: r.from("env", "ANTHROPIC_BASE_URL"),
			Option: optModel, Value: migrate.Provider{Name: endpoint, Title: "Claude Code endpoint", Address: address, API: "anthropic",
				KeyHeader: keyHeader(env)}})
	}
	if name == "" && effort == "" {
		return
	}
	if name == "" {
		from = r.from("alwaysThinkingEnabled")
		if _, ok := env["MAX_THINKING_TOKENS"]; ok {
			from = r.from("env", "MAX_THINKING_TOKENS")
		}
	}
	r.add(migrate.Thing{Key: "model/default", Title: "Model", From: from, Option: optModel,
		Value: migrate.Model{Provider: r.provider(), Name: name, Effort: effort}})
}

// Its API key, of its state or of its settings, and the keys its settings hold for anything else
func (r *reading) keys() {
	env := r.env()
	address := strings.TrimSpace(env["ANTHROPIC_BASE_URL"])
	if key := migrate.Text(r.state["primaryApiKey"]); key != "" {
		r.add(migrate.Thing{Key: "provider/anthropic/key", Title: "Your Anthropic API key", From: fsx.Tilde(r.statePath) + ", primaryApiKey",
			Option: optKeys, Secret: true, Value: migrate.Provider{Name: "anthropic", Variable: "ANTHROPIC_API_KEY", Key: key}})
	}
	taken := map[string]bool{}
	for _, variable := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		key := strings.TrimSpace(env[variable])
		if key == "" {
			continue
		}
		if address != "" && r.provider() == endpoint {
			// The key the endpoint takes, its token first as Claude Code sends it first
			if !taken["endpoint"] {
				r.add(migrate.Thing{Key: "provider/" + endpoint + "/key", Title: "Key of the endpoint of Claude Code", From: r.from("env", variable),
					Option: optKeys, Secret: true, Value: migrate.Provider{Name: endpoint, Address: address, API: "anthropic", Key: key,
						KeyHeader: keyHeader(env)}})
			}
			taken["endpoint"], taken[variable] = true, true
			continue
		}
		if variable == "ANTHROPIC_API_KEY" {
			r.add(migrate.Thing{Key: "provider/anthropic/env-key", Title: "Anthropic API key of its settings", From: r.from("env", variable),
				Option: optKeys, Secret: true, Value: migrate.Provider{Name: "anthropic", Variable: variable, Key: key}})
			taken[variable] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if handled(name) || taken[name] || !secretName(name) || strings.TrimSpace(env[name]) == "" {
			continue
		}
		r.add(migrate.Thing{Key: "variable/" + name, Title: name, From: r.from("env", name), Option: optKeys, Secret: true,
			Value: migrate.Variable{Name: name, Value: env[name], Secret: true}})
	}
	if helper := migrate.Text(r.settings["apiKeyHelper"]); helper != "" {
		r.left("Claude Code ran " + helper + " for its key; give the key on the Providers page, or keep it in ANTHROPIC_API_KEY.")
	}
}

// Header Claude Code sends the endpoint's key in: a bearer token for ANTHROPIC_AUTH_TOKEN, which it reads first, x-api-key for
// ANTHROPIC_API_KEY, and empty when neither is set
func keyHeader(env map[string]string) string {
	switch {
	case strings.TrimSpace(env["ANTHROPIC_AUTH_TOKEN"]) != "":
		return providerconfig.BearerHeader
	case strings.TrimSpace(env["ANTHROPIC_API_KEY"]) != "":
		return providerconfig.XAPIKeyHeader
	}
	return ""
}

// Whether a variable holds a key, a token or a password, by its name
func secretName(name string) bool {
	return config.Credential(name) || redact.SecretName(name) || migrate.SecretKey(name)
}

// Whether a variable of its settings is one this reading takes in its own way
func handled(name string) bool {
	return slices.Contains([]string{"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "MAX_THINKING_TOKENS", "CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX", "BASH_DEFAULT_TIMEOUT_MS"}, name)
}

// Variables only Claude Code reads, by how their names start
var own = []string{"CLAUDE_", "ANTHROPIC_", "DISABLE_", "ENABLE_", "MCP_", "BASH_", "MAX_", "OTEL_", "USE_BUILTIN_RIPGREP", "VERTEX_REGION_"}

// signIn adds a Claude account that uses Claude Code's saved sign-in, when this computer has that sign-in: Claude Code's credentials
// file, or on macOS the account in Claude Code's state file, with the sign-in in the keychain.
func (r *reading) signIn() {
	credentials := filepath.Join(r.root, ".credentials.json")
	from := ""
	switch {
	case fsx.IsFile(credentials):
		from = fsx.Tilde(credentials)
	case runtime.GOOS == "darwin" && r.state["oauthAccount"] != nil:
		from = fsx.Tilde(r.statePath) + ", oauthAccount, and the keychain"
	default:
		return
	}
	r.add(migrate.Thing{Key: "provider/anthropic/claude-code", Title: "Claude sign-in of Claude Code", From: from, Option: optSignIn,
		Value: migrate.Provider{Name: "anthropic", Title: "Claude Code sign-in", SignIn: title},
		Note:  "The account uses the sign-in where Claude Code keeps it, renewed as Claude Code renews it; nothing of it is copied."})
}

// Takes the variables of its settings that hold no key: the time limit of its commands as the one here, those something here reads, and
// those only Claude Code reads left
func (r *reading) variables() {
	env := r.env()
	if ms, ok := migrate.Number(env["BASH_DEFAULT_TIMEOUT_MS"]); ok && ms >= 1000 {
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Timeout, Title: "Time a command may take", From: r.from("env", "BASH_DEFAULT_TIMEOUT_MS"),
			Option: optVariables, Value: migrate.Setting{Key: terminalconfig.Timeout, Value: int(ms / 1000)}})
	}
	var only []string
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if handled(name) || secretName(name) {
			continue
		}
		if slices.ContainsFunc(own, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			only = append(only, name)
			continue
		}
		r.add(migrate.Thing{Key: "variable/" + name, Title: name, From: r.from("env", name), Option: optVariables,
			Value: migrate.Variable{Name: name, Value: env[name]}})
	}
	if len(only) > 0 {
		r.left("Variables only Claude Code reads: " + strings.Join(only, ", ") + ".")
	}
}

// Reads the command a rule of Claude Code names: Bash alone for every command, Bash(command) for one, a trailing :* for any arguments
func command(rule string) (string, bool) {
	rule = strings.TrimSpace(rule)
	if rule == "Bash" || rule == "Bash(*)" {
		return "*", true
	}
	inner, ok := strings.CutPrefix(rule, "Bash(")
	if !ok || !strings.HasSuffix(inner, ")") {
		return "", false
	}
	inner = strings.TrimSpace(strings.TrimSuffix(inner, ")"))
	if prefix, ok := strings.CutSuffix(inner, ":*"); ok {
		return strings.TrimSpace(prefix) + "*", true
	}
	return inner, inner != ""
}

// The site of a rule of Claude Code's web fetches, WebFetch(domain:example.com)
func domain(rule string) (string, bool) {
	inner, ok := strings.CutPrefix(strings.TrimSpace(rule), "WebFetch(domain:")
	if !ok || !strings.HasSuffix(inner, ")") {
		return "", false
	}
	site := strings.TrimSpace(strings.TrimSuffix(inner, ")"))
	return site, site != ""
}

// Rules of the commands it ran without asking and of those it never ran, the sites it never fetched as the web blocklist, rules of MCP
// servers and tools with the servers. What it asked before running, which icebath asks too, said
func (r *reading) permissions() {
	permissions := migrate.Table(r.settings, "permissions")
	var other, asked []string
	for _, list := range []string{"allow", "deny", "ask"} {
		deny := list == "deny"
		var sites []string
		for _, rule := range migrate.Texts(permissions[list]) {
			if pattern, ok := command(rule); ok {
				switch list {
				case "ask":
					asked = append(asked, pattern)
				default:
					thing := migrate.Thing{Key: "rule/" + list + "/" + pattern, Title: "Run " + pattern + " without asking",
						From: r.from("permissions", list), Option: optPermissions, Value: migrate.Rule{Pattern: pattern, Deny: deny}}
					if deny {
						thing.Title = "Never run " + pattern
					}
					if pattern == "*" {
						thing.Note = "It stands for every command, as Bash alone did in Claude Code."
					}
					r.add(thing)
				}
				continue
			}
			if site, ok := domain(rule); ok {
				if deny {
					sites = append(sites, site)
				}
				continue
			}
			if strings.HasPrefix(rule, "mcp__") {
				if deny {
					r.denied = append(r.denied, rule)
				}
				continue
			}
			other = append(other, rule)
		}
		if len(sites) > 0 {
			r.add(migrate.Thing{Key: "setting/" + webconfig.BlocklistDomains, Title: "Sites never opened", From: r.from("permissions", "deny"),
				Option: optPermissions, Value: migrate.Setting{Key: webconfig.BlocklistDomains, Value: sites, Add: true}})
			r.add(migrate.Thing{Key: "setting/" + webconfig.BlocklistEnabled, Title: "Blocklist of sites on", From: r.from("permissions", "deny"),
				Option: optPermissions, Value: migrate.Setting{Key: webconfig.BlocklistEnabled, Value: true}})
		}
	}
	if len(asked) > 0 {
		r.note("Claude Code asked before " + strings.Join(asked, ", ") + "; icebath asks before every command it is not told to run, so they " +
			"ask here too.")
	}
	if len(other) > 0 {
		r.left("Rules of its other tools, such as the files it may read and write, which approvals here do not gate: " +
			strings.Join(other, ", ") + ".")
	}
	if dirs := migrate.Texts(permissions["additionalDirectories"]); len(dirs) > 0 {
		r.left("Folders beyond the project it could work in (" + strings.Join(dirs, ", ") + "): the agent here works in any folder you give it.")
	}
}

// Its permission mode as the approval mode: every command at once when it skipped asking, otherwise asking before risky commands. Its plan
// mode, which only reads, has no mode here
func (r *reading) approvals() {
	mode := migrate.Text(migrate.Table(r.settings, "permissions")["defaultMode"])
	mapped := map[string]string{"bypassPermissions": approvalsconfig.Off, "default": approvalsconfig.Manual,
		"acceptEdits": approvalsconfig.Manual}[mode]
	switch {
	case mode == "":
		return
	case mapped == "":
		r.left("Its permission mode " + mode + ", which has no approval mode here.")
		return
	}
	r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Asking before risky commands", From: r.from("permissions", "defaultMode"),
		Option: optApprovals, Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
}

// Hook points of the events of Claude Code
var events = map[string]string{"PreToolUse": hooks.PreToolCall, "PostToolUse": hooks.PostToolCall, "UserPromptSubmit": hooks.PreLLMCall,
	"Stop": hooks.SessionEnd, "SubagentStop": hooks.SubagentStop, "SubagentStart": hooks.SubagentStart, "SessionStart": hooks.SessionStart,
	"SessionEnd": hooks.SessionFinalize, "Notification": hooks.HumanInputRequest, "PermissionRequest": hooks.PreApprovalRequest}

// Names of the tools of Claude Code as icebath names its own
var tools = map[string]string{"Bash": "terminal", "Read": "read_file", "Write": "write_file", "Edit": "patch", "MultiEdit": "patch",
	"NotebookEdit": "patch", "Glob": "search_files", "Grep": "search_files", "WebFetch": "web_extract", "WebSearch": "web_search",
	"Task": "delegate_task", "Agent": "delegate_task", "TodoWrite": "todo"}

// Turns a matcher of Claude Code's tools into one of icebath's: each name it lists the tool of icebath it stands for, every tool for none
func matcher(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || text == "*" || text == ".*" {
		return ""
	}
	var out []string
	for _, part := range strings.Split(text, "|") {
		part = strings.TrimSpace(part)
		if mapped, ok := tools[part]; ok {
			part = mapped
		}
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return strings.Join(out, "|")
}

// Text quoted as one word of a shell
func quoted(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// The command of a hook of Claude Code as a hook here runs it: the folders of its plugin in place of the variables that name them, and one
// that uses what a shell gives, such as pipes or variables, run by a shell, with CLAUDE_PROJECT_DIR the folder it runs in as Claude Code set
// it
func (r *reading) hookCommand(command string, plugin *installed) string {
	command = strings.TrimSpace(command)
	if plugin != nil {
		command = r.rooted(command, *plugin)
	}
	project := strings.Contains(command, "CLAUDE_PROJECT_DIR")
	command = strings.ReplaceAll(command, "${CLAUDE_PROJECT_DIR}", "$CLAUDE_PROJECT_DIR")
	if !project && !strings.ContainsAny(command, "|&;<>()$`*?\n") {
		return command
	}
	script := command
	if project {
		script = `test -n "$CLAUDE_PROJECT_DIR" || CLAUDE_PROJECT_DIR="$PWD"; export CLAUDE_PROJECT_DIR; ` + command
	}
	shell := "sh"
	if runtime.GOOS == "windows" {
		// Claude Code runs its hooks with the bash of Git for Windows there
		shell = "bash"
	}
	return shell + " -c " + quoted(script)
}

// First characters of a digest, which tell things of one kind apart in their keys
func short(digest string) string {
	return digest[:min(12, len(digest))]
}

// Reads the hooks of a table of them, as Claude Code's settings and its plugins write them: each event a list of matchers, each with its
// hooks. For a plugin's, nil for your own, the plugin's folders in place of the variables that name them and its name in the key of each
func (r *reading) hooks(holder map[string]any, from, option string, plugin *installed) {
	table := migrate.Table(holder, "hooks")
	if len(table) == 0 {
		return
	}
	if migrate.Truth(r.settings["disableAllHooks"]) {
		r.note("Claude Code had its hooks off, so they stay out.")
		return
	}
	for _, event := range slices.Sorted(maps.Keys(table)) {
		point, known := events[event]
		groups, _ := table[event].([]any)
		for _, raw := range groups {
			group, _ := raw.(map[string]any)
			pattern := migrate.Text(group["matcher"])
			list, _ := group["hooks"].([]any)
			for _, rawHook := range list {
				hook, _ := rawHook.(map[string]any)
				kind := migrate.Text(hook["type"])
				text := migrate.Text(hook["command"])
				switch {
				case !known:
					r.left("The " + event + " hook has no matching icebath event: " + text + ".")
					continue
				case kind != "" && kind != "command":
					r.left("The " + event + " hook asks the model instead of running a command, and icebath hooks only run commands.")
					continue
				case text == "":
					continue
				}
				value := migrate.Hook{Event: point, Command: r.hookCommand(text, plugin)}
				if info, ok := hooks.PointOf(point); ok && info.Tool {
					value.Matcher = matcher(pattern)
				}
				if seconds, ok := migrate.Number(hook["timeout"]); ok && seconds > 0 {
					value.Timeout = int(seconds)
				}
				key := "hook/" + point + "/" + short(migrate.Digest(value))
				name := event + " hook"
				if plugin != nil {
					key, name = "hook/"+migrate.Slug(plugin.name, "plugin")+"/"+point+"/"+short(migrate.Digest(value)), name+" from the plugin "+
						plugin.name
				}
				r.add(migrate.Thing{Key: key, Title: name, From: from + "." + event, Option: option, Value: value,
					Note: "It is handed icebath's events in the shape Claude Code's hooks read, the tools by icebath's names."})
			}
		}
	}
}

// Settings of Claude Code read above, and those that are only its own: everything else of its settings, which has no place here, said
func (r *reading) unmapped() {
	read := []string{"$schema", "model", "env", "permissions", "hooks", "enabledPlugins", "apiKeyHelper", "alwaysThinkingEnabled",
		"mcpServers", "enableAllProjectMcpServers", "enabledMcpjsonServers", "disabledMcpjsonServers", "disableAllHooks", "extraKnownMarketplaces"}
	var rest []string
	for _, key := range slices.Sorted(maps.Keys(r.settings)) {
		if !slices.Contains(read, key) {
			rest = append(rest, key)
		}
	}
	if len(rest) > 0 {
		r.left(fmt.Sprintf("Settings of Claude Code alone, such as its look and its status line: %s.", strings.Join(rest, ", ")))
	}
}
