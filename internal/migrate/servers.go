package migrate

import (
	"regexp"
	"slices"
	"strings"
)

// A value that only names a variable, as ${NAME}, ${env:NAME} or $NAME, which is no secret of its own
var reference = regexp.MustCompile(`^\$(\{(env:)?[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)

// Whether a value of a variable or a header is a secret to keep apart: its name says so and it is no reference to a variable
func secretValue(name, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || reference.MatchString(value) {
		return false
	}
	if strings.EqualFold(name, "authorization") || strings.EqualFold(name, "proxy-authorization") || strings.EqualFold(name, "cookie") {
		return !strings.Contains(value, "${")
	}
	return SecretKey(name) && !strings.Contains(value, "${")
}

// ServerOf reads an MCP server entry in the format most agent programs use: command, args, env and cwd for a local program, url (or
// serverUrl, httpUrl) and headers for an HTTP server, disabled or enabled, and a timeout. Variables and headers with secret names or
// values are stored separately. It returns false for an entry without a command or an address.
func ServerOf(name string, entry map[string]any) (Server, bool) {
	server := Server{Name: name}
	for _, key := range []string{"url", "serverUrl", "httpUrl"} {
		if url := Text(entry[key]); url != "" {
			server.URL = url
			break
		}
	}
	if server.URL == "" {
		server.Command = Text(entry["command"])
		server.Args = Texts(entry["args"])
		// A command written as one line with its arguments is split as a shell splits it
		if len(server.Args) == 0 && strings.Contains(server.Command, " ") && !strings.ContainsAny(server.Command, `"'\`) {
			words := strings.Fields(server.Command)
			server.Command, server.Args = words[0], words[1:]
		}
		server.Cwd = Text(entry["cwd"])
	}
	if server.URL == "" && server.Command == "" {
		return Server{}, false
	}
	for variable, value := range Strings(entry["env"]) {
		if secretValue(variable, value) {
			if server.Secrets == nil {
				server.Secrets = map[string]string{}
			}
			server.Secrets[variable] = value
			continue
		}
		if server.Env == nil {
			server.Env = map[string]string{}
		}
		server.Env[variable] = value
	}
	for header, value := range Strings(entry["headers"]) {
		if secretValue(header, value) {
			if server.SecretHeaders == nil {
				server.SecretHeaders = map[string]string{}
			}
			server.SecretHeaders[header] = value
			continue
		}
		if server.Headers == nil {
			server.Headers = map[string]string{}
		}
		server.Headers[header] = value
	}
	if disabled, ok := entry["disabled"]; ok {
		server.Off = Truth(disabled)
	}
	if enabled, ok := entry["enabled"]; ok {
		server.Off = !Truth(enabled)
	}
	if timeout, ok := Number(entry["timeout"]); ok && timeout > 0 {
		// A timeout above ten minutes is one of milliseconds, as some programs write it
		if timeout > 600 {
			timeout /= 1000
		}
		server.Timeout = timeout
	}
	return server, true
}

// Reads a table of entries by name as servers, sorted by name
func ServersOf(table map[string]any) []Server {
	var out []Server
	for name, raw := range table {
		entry, _ := raw.(map[string]any)
		if server, ok := ServerOf(name, entry); ok {
			out = append(out, server)
		}
	}
	slices.SortFunc(out, func(a, b Server) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Thing of a server read from a file
func ServerThing(server Server, from, option string) Thing {
	return Thing{Key: "server/" + Slug(server.Name, "server"), Title: "MCP server " + server.Name, From: from, Option: option, Value: server}
}
