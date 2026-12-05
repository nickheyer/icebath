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

// Kinds of icebath of the providers Codex has of its own
const (
	chatGPT   = "openai-codex"
	openAIAPI = "openai-api"
)

// Address of the Ollama of this computer, which Codex's oss and ollama providers reach
const ollama = "http://localhost:11434/v1"

// Whether Codex signs in with a ChatGPT account rather than an API key
func (r *reading) account() bool {
	return token(r.auth, "access_token") != "" && (migrate.Text(r.auth["OPENAI_API_KEY"]) == "" ||
		strings.EqualFold(migrate.Text(r.config["preferred_auth_method"]), "chatgpt"))
}

// Reads one token of the sign-in Codex keeps, by its name within tokens
func token(auth map[string]any, name string) string {
	return migrate.Text(migrate.Table(auth, "tokens")[name])
}

// Tells which provider the model goes through, as the agent's model names it: ChatGPT or the OpenAI API for Codex's own, the provider of
// its own otherwise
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

// Takes the providers its config adds, each at its address with the variable it read its key from, and the Ollama of this computer when
// the model goes through it
func (r *reading) providers() {
	table := migrate.Table(r.config, "model_providers")
	for _, id := range slices.Sorted(maps.Keys(table)) {
		entry, _ := table[id].(map[string]any)
		address := migrate.Text(entry["base_url"])
		if address == "" {
			r.left("The provider " + id + " of its config names no address.")
			continue
		}
		value := migrate.Provider{Name: id, Title: strs.Filled(migrate.Text(entry["name"]), id), Address: address,
			API: strs.Filled(migrate.Text(entry["wire_api"]), "chat"), Variable: migrate.Text(entry["env_key"])}
		thing := migrate.Thing{Key: "provider/" + migrate.Slug(id, "provider"), Title: "Provider " + value.Title,
			From: fsx.Tilde(r.configPath) + ", model_providers." + id, Option: optProviders, Value: value}
		if value.Variable != "" {
			thing.Note = "It reads its key from " + value.Variable + " as Codex did; set it in the profile's .env if your shell set it."
		}
		if len(migrate.Table(entry, "http_headers"))+len(migrate.Table(entry, "env_http_headers"))+len(migrate.Table(entry, "query_params")) > 0 {
			r.left("Headers and address parameters of the provider " + id + ", which you give on its page.")
		}
		r.add(thing)
	}
	if r.provider() == "ollama" {
		r.add(migrate.Thing{Key: "provider/ollama", Title: "Ollama of this computer", From: r.from("model_provider"), Option: optProviders,
			Value: migrate.Provider{Name: "ollama", Title: "Ollama", Address: ollama, API: "chat"}})
	}
}

// Reads the model it answered with through its provider, and how hard it reasoned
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

// Its OpenAI API key, and an account of ChatGPT that uses the sign-in it keeps
func (r *reading) keys() {
	if key := migrate.Text(r.auth["OPENAI_API_KEY"]); key != "" {
		r.add(migrate.Thing{Key: "provider/openai-api/key", Title: "Your OpenAI API key", From: fsx.Tilde(r.authPath) + ", OPENAI_API_KEY",
			Option: optKeys, Secret: true, Value: migrate.Provider{Name: openAIAPI, Variable: "OPENAI_API_KEY", Key: key}})
	}
	if token(r.auth, "access_token") != "" {
		r.add(migrate.Thing{Key: "provider/openai-codex/codex", Title: "ChatGPT sign-in of Codex", From: fsx.Tilde(r.authPath) + ", tokens",
			Option: optSignIn, Value: migrate.Provider{Name: chatGPT, Title: "Codex CLI sign-in", SignIn: title},
			Note: "The account uses the sign-in where Codex keeps it, and renews it there, so Codex and icebath share it; nothing of it is copied."})
	} else if store := migrate.Text(r.raw["cli_auth_credentials_store"]); store == "keyring" {
		r.left("Codex keeps its sign-in in the keyring of this computer, where icebath does not reach it; sign in to ChatGPT on the " +
			"Providers page.")
	}
}

// Its approval policy as the approval mode: never asking as approvals off, otherwise asking before risky commands. Its sandbox said
func (r *reading) approvals() {
	policy := migrate.Text(r.config["approval_policy"])
	mapped := map[string]string{"never": approvalsconfig.Off, "on-request": approvalsconfig.Manual, "on-failure": approvalsconfig.Manual,
		"untrusted": approvalsconfig.Manual}[policy]
	switch {
	case policy == "":
	case mapped == "":
		r.left("Its approval policy " + policy + ", which has no approval mode here.")
	default:
		r.add(migrate.Thing{Key: "setting/" + approvalsconfig.Mode, Title: "Asking before risky commands", From: r.from("approval_policy"),
			Option: optApprovals, Value: migrate.Setting{Key: approvalsconfig.Mode, Value: mapped}})
	}
	if sandbox := migrate.Text(r.config["sandbox_mode"]); sandbox != "" && sandbox != "danger-full-access" {
		r.left("Codex ran its commands in its sandbox (" + sandbox + "); here they run where the terminal's backend says, such as Docker in " +
			"/settings terminal.")
	}
}

// server reads an MCP server entry from the Codex config: its headers, including headers read from variables, its bearer token variable,
// its forwarded variables, its time limits and its enabled and disabled tools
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

// Its MCP servers
func (r *reading) servers() {
	table := migrate.Table(r.config, "mcp_servers")
	for _, name := range slices.Sorted(maps.Keys(table)) {
		entry, _ := table[name].(map[string]any)
		server, ok := r.server(name, entry)
		if !ok {
			r.left("The MCP server " + name + " has neither a command nor an address.")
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
			thing.Note = "It reads " + strings.Join(append(read, server.Passed...), ", ") + " from the environment as Codex handed them; set " +
				"them in the profile's .env if your shell set them."
		}
		r.add(thing)
	}
}

// The program Codex ran when a turn ended, as a hook of each reply's end
func (r *reading) notify() {
	words := migrate.Texts(r.config["notify"])
	if len(words) == 0 {
		return
	}
	r.add(migrate.Thing{Key: "hook/notify", Title: "Notify program", From: r.from("notify"), Option: optHooks,
		Value: migrate.Hook{Event: hooks.SessionEnd, Command: strs.Quote(words...)},
		Note:  "Codex handed it a turn as JSON after its arguments; here it is handed the end of each reply as JSON on its input."})
}

// Settings of Codex read above, and those only Codex has: everything else of its config said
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
		r.left("Settings of Codex alone, such as its look, its sandbox and its history: " + strings.Join(rest, ", ") + ".")
	}
}
