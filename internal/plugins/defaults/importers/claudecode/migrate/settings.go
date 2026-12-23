package migrate

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// memory imports CLAUDE.md and global rules as agent notes, noting project-level CLAUDE.md files left in place.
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
			thing.Note = "Scoped to " + strings.Join(paths, ", ") + " in Claude Code; applies globally in icebath."
		}
		r.add(thing)
	}
	// Project CLAUDE.md files stay in their repositories where the agent reads them automatically.
	var projects []string
	for _, project := range slices.Sorted(maps.Keys(migrate.Table(r.state, "projects"))) {
		if fsx.IsFile(filepath.Join(project, "CLAUDE.md")) || fsx.IsFile(filepath.Join(project, ".claude", "CLAUDE.md")) {
			projects = append(projects, fsx.Tilde(project))
		}
	}
	if len(projects) > 0 {
		r.note("Project CLAUDE.md files remain in their project directories where the agent reads them: " + strings.Join(projects, ", ") + ".")
	}
}

// Provider name for a custom Claude Code ANTHROPIC_BASE_URL endpoint.
const endpoint = "claude-code-endpoint"

// env returns the configured environment variable map from settings.
func (r *reading) env() map[string]string {
	return migrate.Strings(r.settings["env"])
}

// provider selects the provider implied by Claude Code settings (Bedrock, Google Vertex AI, custom endpoint, or Anthropic).
func (r *reading) provider() string {
	env := r.env()
	switch {
	case migrate.Truth(env["CLAUDE_CODE_USE_BEDROCK"]):
		return "bedrock"
	case migrate.Truth(env["CLAUDE_CODE_USE_VERTEX"]):
		return "google"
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
	// Add the custom endpoint provider before the model and key entries that reference it.
	if address := strings.TrimSpace(env["ANTHROPIC_BASE_URL"]); address != "" && r.provider() == endpoint {
		r.add(migrate.Thing{Key: "provider/" + endpoint, Title: "Claude Code endpoint", From: r.from("env", "ANTHROPIC_BASE_URL"),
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

// keys imports API keys and secret environment variables from Claude Code state and settings.
func (r *reading) keys() {
	env := r.env()
	address := strings.TrimSpace(env["ANTHROPIC_BASE_URL"])
	if key := migrate.Text(r.state["primaryApiKey"]); key != "" {
		r.add(migrate.Thing{Key: "provider/anthropic/key", Title: "Anthropic API key", From: fsx.Tilde(r.statePath) + ", primaryApiKey",
			Option: optKeys, Secret: true, Value: migrate.Provider{Name: "anthropic", Variable: "ANTHROPIC_API_KEY", Key: key}})
	}
	taken := map[string]bool{}
	for _, variable := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		key := strings.TrimSpace(env[variable])
		if key == "" {
			continue
		}
		if address != "" && r.provider() == endpoint {
			// Prefer ANTHROPIC_AUTH_TOKEN over ANTHROPIC_API_KEY, matching Claude Code precedence.
			if !taken["endpoint"] {
				r.add(migrate.Thing{Key: "provider/" + endpoint + "/key", Title: "Claude Code endpoint key", From: r.from("env", variable),
					Option: optKeys, Secret: true, Value: migrate.Provider{Name: endpoint, Address: address, API: "anthropic", Key: key,
						KeyHeader: keyHeader(env)}})
			}
			taken["endpoint"], taken[variable] = true, true
			continue
		}
		if variable == "ANTHROPIC_API_KEY" {
			r.add(migrate.Thing{Key: "provider/anthropic/env-key", Title: "Anthropic API key from settings", From: r.from("env", variable),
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
		r.left("Claude Code used apiKeyHelper (" + helper + "). Configure the key with /providers or set ANTHROPIC_API_KEY.")
	}
}

// keyHeader returns the HTTP authentication header name matching configured Claude Code env credentials.
func keyHeader(env map[string]string) string {
	switch {
	case strings.TrimSpace(env["ANTHROPIC_AUTH_TOKEN"]) != "":
		return providerconfig.BearerHeader
	case strings.TrimSpace(env["ANTHROPIC_API_KEY"]) != "":
		return providerconfig.XAPIKeyHeader
	}
	return ""
}

// secretName reports whether name looks like an API key, token, or password variable.
func secretName(name string) bool {
	return config.Credential(name) || redact.SecretName(name) || migrate.SecretKey(name)
}

// handled reports whether name is processed directly by a specialized importer step.
func handled(name string) bool {
	return slices.Contains([]string{"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "MAX_THINKING_TOKENS", "CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX", "BASH_DEFAULT_TIMEOUT_MS"}, name)
}

// Environment variable prefixes specific to Claude Code.
var own = []string{"CLAUDE_", "ANTHROPIC_", "DISABLE_", "ENABLE_", "MCP_", "BASH_", "MAX_", "OTEL_", "USE_BUILTIN_RIPGREP", "VERTEX_REGION_"}

// signIn adds an Anthropic account backed by Claude Code's existing credentials file or macOS keychain entry.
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
	r.add(migrate.Thing{Key: "provider/anthropic/claude-code", Title: "Claude Code sign-in", From: from, Option: optSignIn,
		Value: migrate.Provider{Name: "anthropic", Title: "Claude Code sign-in", SignIn: title},
		Note:  "Reuses the stored Claude Code sign-in and token refreshes in place without copying credentials."})
}

// variables imports non-secret settings env vars and command timeouts, noting Claude Code-only variables skipped.
func (r *reading) variables() {
	env := r.env()
	if ms, ok := migrate.Number(env["BASH_DEFAULT_TIMEOUT_MS"]); ok && ms >= 1000 {
		r.add(migrate.Thing{Key: "setting/" + terminalconfig.Timeout, Title: "Command timeout", From: r.from("env", "BASH_DEFAULT_TIMEOUT_MS"),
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
		r.left("Claude Code-only environment variables skipped: " + strings.Join(only, ", ") + ".")
	}
}

// command extracts a terminal command allow/deny pattern from a Claude Code Bash(...) permission rule.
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

// domain extracts a domain from a Claude Code WebFetch(domain:...) rule.
func domain(rule string) (string, bool) {
	inner, ok := strings.CutPrefix(strings.TrimSpace(rule), "WebFetch(domain:")
	if !ok || !strings.HasSuffix(inner, ")") {
		return "", false
	}
	site := strings.TrimSpace(strings.TrimSuffix(inner, ")"))
	return site, site != ""
}

// permissions imports Bash allow/deny rules, WebFetch domain blocks, and MCP denial rules.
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
						thing.Note = "Matches all commands, equivalent to Bash in Claude Code."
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
			r.add(migrate.Thing{Key: "setting/" + webconfig.BlocklistDomains, Title: "Blocked domains", From: r.from("permissions", "deny"),
				Option: optPermissions, Value: migrate.Setting{Key: webconfig.BlocklistDomains, Value: sites, Add: true}})
			r.add(migrate.Thing{Key: "setting/" + webconfig.BlocklistEnabled, Title: "Enable domain blocklist", From: r.from("permissions", "deny"),
				Option: optPermissions, Value: migrate.Setting{Key: webconfig.BlocklistEnabled, Value: true}})
		}
	}
	if len(asked) > 0 {
		r.note("Claude Code prompted before " + strings.Join(asked, ", ") + "; icebath prompts before all unapproved commands by default.")
	}
	if len(other) > 0 {
		r.left("Non-shell tool permission rules are not gated by command approvals in icebath: " + strings.Join(other, ", ") + ".")
	}
	if dirs := migrate.Texts(permissions["additionalDirectories"]); len(dirs) > 0 {
		r.left("Additional directories (" + strings.Join(dirs, ", ") + ") are unnecessary; the agent can access any directory you specify.")
	}
}

// approvals maps Claude Code defaultMode to the icebath approval mode.
func (r *reading) approvals() {
	mode := migrate.Text(migrate.Table(r.settings, "permissions")["defaultMode"])
	mapped := map[string]string{"bypassPermissions": approvalsconfig.Off, "default": approvalsconfig.Manual,
		"acceptEdits": approvalsconfig.Manual}[mode]
	switch {
	case mode == "":
		return
	case mapped == "":
		r.left("Permission mode " + mode + " has no matching approval mode in icebath.")
		return
	}
	r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Approval mode", From: r.from("permissions", "defaultMode"),
		Option: optApprovals, Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
}

// Mapping from Claude Code hook events to icebath hook points, built on first use.
var events = sync.OnceValue(func() map[string]string {
	return map[string]string{"PreToolUse": hooks.PreToolCall, "PostToolUse": hooks.PostToolCall, "UserPromptSubmit": hooks.PreLLMCall,
		"Stop": hooks.SessionEnd, "SubagentStop": hooks.SubagentStop, "SubagentStart": hooks.SubagentStart, "SessionStart": hooks.SessionStart,
		"SessionEnd": hooks.SessionFinalize, "Notification": hooks.HumanInputRequest, "PermissionRequest": hooks.PreApprovalRequest}
})

// Mapping from Claude Code tool names to icebath tool names, built on first use.
var tools = sync.OnceValue(func() map[string]string {
	return map[string]string{"Bash": "terminal", "Read": "read_file", "Write": "write_file", "Edit": "patch", "MultiEdit": "patch",
		"NotebookEdit": "patch", "Glob": "search_files", "Grep": "search_files", "WebFetch": "web_extract", "WebSearch": "web_search",
		"Task": "delegate_task", "Agent": "delegate_task", "TodoWrite": "todo"}
})

// matcher translates a Claude Code tool matcher pattern to icebath tool names.
func matcher(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || text == "*" || text == ".*" {
		return ""
	}
	var out []string
	names := tools()
	for _, part := range strings.Split(text, "|") {
		part = strings.TrimSpace(part)
		if mapped, ok := names[part]; ok {
			part = mapped
		}
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return strings.Join(out, "|")
}

// quoted wraps text in single quotes for sh -c / bash -c invocation.
func quoted(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// hookCommand wraps Claude Code hook commands that use shell syntax or CLAUDE_PROJECT_DIR in a shell invocation.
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
		// Claude Code runs hooks via Git Bash on Windows.
		shell = "bash"
	}
	return shell + " -c " + quoted(script)
}

// short returns a 12-character digest prefix for migration item keys.
func short(digest string) string {
	return digest[:min(12, len(digest))]
}

// hooks imports command hooks from settings or plugin hook definitions.
func (r *reading) hooks(holder map[string]any, from, option string, plugin *installed) {
	table := migrate.Table(holder, "hooks")
	if len(table) == 0 {
		return
	}
	if migrate.Truth(r.settings["disableAllHooks"]) {
		r.note("Hooks are disabled in Claude Code settings; skipping.")
		return
	}
	points := events()
	for _, event := range slices.Sorted(maps.Keys(table)) {
		point, known := points[event]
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
					r.left("Hook event " + event + " has no matching icebath event: " + text + ".")
					continue
				case kind != "" && kind != "command":
					r.left("Skipped prompt-based " + event + " hook; icebath hooks only execute commands.")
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
					key, name = "hook/"+migrate.Slug(plugin.name, "plugin")+"/"+point+"/"+short(migrate.Digest(value)), name+" from plugin "+
						plugin.name
				}
				r.add(migrate.Thing{Key: key, Title: name, From: from + "." + event, Option: option, Value: value,
					Note: "Receives icebath events formatted for Claude Code hooks, using icebath tool names."})
			}
		}
	}
}

// unmapped records Claude Code settings keys that have no equivalent in icebath.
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
		r.left(fmt.Sprintf("Claude Code-specific settings skipped: %s.", strings.Join(rest, ", ")))
	}
}
