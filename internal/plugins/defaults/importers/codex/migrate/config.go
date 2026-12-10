package migrate

import (
	"maps"
	"slices"
	"strings"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Built-in provider IDs used for Codex OpenAI backends.
const (
	chatGPT   = "openai"
	openAIAPI = "openai"
)

// Default local Ollama OpenAI-compatible endpoint.
const ollama = "http://localhost:11434/v1"

// account reports whether Codex is configured to authenticate via ChatGPT OAuth tokens rather than an API key.
func (r *reading) account() bool {
	return token(r.auth, "access_token") != "" && (migrate.Text(r.auth["OPENAI_API_KEY"]) == "" ||
		strings.EqualFold(migrate.Text(r.config["preferred_auth_method"]), "chatgpt"))
}

// token extracts a named string field from auth.json's tokens map.
func token(auth map[string]any, name string) string {
	return migrate.Text(migrate.Table(auth, "tokens")[name])
}

// provider maps Codex's configured model_provider to the icebath provider name.
func (r *reading) provider() string {
	switch id := migrate.Text(r.config["model_provider"]); id {
	case "", "openai":
		if r.account() {
			return chatGPT
		}
		return openAIAPI
	case "oss", "ollama":
		return "ollama"
	default:
		return id
	}
}

// providers imports custom model_providers entries and local Ollama when selected.
func (r *reading) providers() {
	table := migrate.Table(r.config, "model_providers")
	for _, id := range slices.Sorted(maps.Keys(table)) {
		entry, _ := table[id].(map[string]any)
		address := migrate.Text(entry["base_url"])
		if address == "" {
			r.left("Provider " + id + " in config does not specify a base_url.")
			continue
		}
		value := migrate.Provider{Name: id, Title: strs.Filled(migrate.Text(entry["name"]), id), Address: address,
			API: strs.Filled(migrate.Text(entry["wire_api"]), "chat"), Variable: migrate.Text(entry["env_key"])}
		thing := migrate.Thing{Key: "provider/" + migrate.Slug(id, "provider"), Title: "Provider " + value.Title,
			From: fsx.Tilde(r.configPath) + ", model_providers." + id, Option: optProviders, Value: value}
		if value.Variable != "" {
			thing.Note = "Reads its API key from " + value.Variable + "; set it in the profile .env if previously exported in your shell."
		}
		if len(migrate.Table(entry, "http_headers"))+len(migrate.Table(entry, "env_http_headers"))+len(migrate.Table(entry, "query_params")) > 0 {
			r.left("Custom HTTP headers and query parameters for provider " + id + " must be configured on the Providers page.")
		}
		r.add(thing)
	}
	if r.provider() == "ollama" {
		r.add(migrate.Thing{Key: "provider/ollama", Title: "Local Ollama", From: r.from("model_provider"), Option: optProviders,
			Value: migrate.Provider{Name: "ollama", Title: "Ollama", Address: ollama, API: "chat"}})
	}
}

// model imports Codex's configured model name and reasoning effort.
func (r *reading) model() {
	name := migrate.Text(r.config["model"])
	effort := strings.ToLower(migrate.Text(r.config["model_reasoning_effort"]))
	if name == "" && effort == "" {
		return
	}
	from := r.from("model")
	if name == "" {
		from = r.from("model_reasoning_effort")
	}
	r.add(migrate.Thing{Key: "model/default", Title: "Model", From: from, Option: optModel,
		Value: migrate.Model{Provider: r.provider(), Name: name, Effort: effort}})
}

// keys imports the OpenAI API key and ChatGPT OAuth sign-in from auth.json.
func (r *reading) keys() {
	if key := migrate.Text(r.auth["OPENAI_API_KEY"]); key != "" {
		r.add(migrate.Thing{Key: "provider/openai/key", Title: "OpenAI API key", From: fsx.Tilde(r.authPath) + ", OPENAI_API_KEY",
			Option: optKeys, Secret: true, Value: migrate.Provider{Name: openAIAPI, Variable: "OPENAI_API_KEY", Key: key}})
	}
	if token(r.auth, "access_token") != "" {
		r.add(migrate.Thing{Key: "provider/openai/codex", Title: "Codex ChatGPT sign-in", From: fsx.Tilde(r.authPath) + ", tokens",
			Option: optSignIn, Value: migrate.Provider{Name: chatGPT, Title: "Codex CLI sign-in", SignIn: title},
			Note: "Reuses the stored Codex sign-in and token refreshes in place without copying credentials."})
	} else if store := migrate.Text(r.raw["cli_auth_credentials_store"]); store == "keyring" {
		r.left("Codex stores credentials in the system keyring, which icebath cannot read; sign in to ChatGPT on the Providers page.")
	}
}

// approvals maps Codex's approval_policy to icebath's approval mode and notes unsupported sandbox settings.
func (r *reading) approvals() {
	policy := migrate.Text(r.config["approval_policy"])
	mapped := map[string]string{"never": approvalsconfig.Off, "on-request": approvalsconfig.Manual, "on-failure": approvalsconfig.Manual,
		"untrusted": approvalsconfig.Manual}[policy]
	switch {
	case policy == "":
	case mapped == "":
		r.left("Approval policy " + policy + " has no matching approval mode in icebath.")
	default:
		r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Approval mode", From: r.from("approval_policy"),
			Option: optApprovals, Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
	}
	if sandbox := migrate.Text(r.config["sandbox_mode"]); sandbox != "" && sandbox != "danger-full-access" {
		r.left("Codex sandbox mode (" + sandbox + ") does not apply here; commands use the configured terminal backend " +
			"(such as Docker in /settings terminal).")
	}
}

// server parses one Codex mcp_servers entry including headers, bearer env vars, timeouts, and tool filters.
func (r *reading) server(name string, entry map[string]any) (migrate.Server, bool) {
	shaped := map[string]any{}
	for key, value := range entry {
		shaped[key] = value
	}
	shaped["headers"] = entry["http_headers"]
	delete(shaped, "timeout")
	server, ok := migrate.ServerOf(name, shaped)
	if !ok {
		return server, false
	}
	for header, variable := range migrate.Strings(entry["env_http_headers"]) {
		if server.Headers == nil {
			server.Headers = map[string]string{}
		}
		server.Headers[header] = "${" + variable + "}"
	}
	if variable := migrate.Text(entry["bearer_token_env_var"]); variable != "" {
		if server.Headers == nil {
			server.Headers = map[string]string{}
		}
		server.Headers["Authorization"] = "Bearer ${" + variable + "}"
	}
	server.Passed = migrate.Texts(entry["env_vars"])
	if seconds, ok := migrate.Number(entry["startup_timeout_sec"]); ok && seconds > 0 {
		server.Connect = seconds
	} else if ms, ok := migrate.Number(entry["startup_timeout_ms"]); ok && ms > 0 {
		server.Connect = ms / 1000
	}
	if seconds, ok := migrate.Number(entry["tool_timeout_sec"]); ok && seconds > 0 {
		server.Timeout = seconds
	}
	server.Include = migrate.Texts(entry["enabled_tools"])
	server.Exclude = migrate.Texts(entry["disabled_tools"])
	return server, true
}

// servers imports configured Codex MCP servers.
func (r *reading) servers() {
	table := migrate.Table(r.config, "mcp_servers")
	for _, name := range slices.Sorted(maps.Keys(table)) {
		entry, _ := table[name].(map[string]any)
		server, ok := r.server(name, entry)
		if !ok {
			r.left("MCP server " + name + " is missing both a command and a URL.")
			continue
		}
		thing := migrate.ServerThing(server, r.from("mcp_servers", name), optServers)
		var read []string
		for _, value := range server.Headers {
			if strings.Contains(value, "${") {
				read = append(read, strings.TrimSuffix(value[strings.Index(value, "${")+2:], "}"))
			}
		}
		if len(read)+len(server.Passed) > 0 {
			slices.Sort(read)
			thing.Note = "Reads " + strings.Join(append(read, server.Passed...), ", ") +
				" from the environment; set them in the profile .env if previously exported in your shell."
		}
		r.add(thing)
	}
}

// notify imports Codex's notify command as a session-end shell hook.
func (r *reading) notify() {
	words := migrate.Texts(r.config["notify"])
	if len(words) == 0 {
		return
	}
	r.add(migrate.Thing{Key: "hook/notify", Title: "Notify program", From: r.from("notify"), Option: optHooks,
		Value: migrate.Hook{Event: hooks.SessionEnd, Command: strs.Quote(words...)},
		Note:  "Codex passed turn JSON as a CLI argument; icebath sends session-end event JSON on stdin."})
}

// unmapped records Codex config keys that have no equivalent in icebath.
func (r *reading) unmapped() {
	read := []string{"model", "model_provider", "model_providers", "model_reasoning_effort", "approval_policy", "sandbox_mode", "profile",
		"profiles", "mcp_servers", "notify", "preferred_auth_method", "cli_auth_credentials_store"}
	var rest []string
	for _, key := range slices.Sorted(maps.Keys(r.raw)) {
		if !slices.Contains(read, key) {
			rest = append(rest, key)
		}
	}
	if len(rest) > 0 {
		r.left("Codex-specific settings skipped: " + strings.Join(rest, ", ") + ".")
	}
}
