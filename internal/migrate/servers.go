package migrate

import (
	"regexp"
	"slices"
	"strings"
)

// Matches env-var references like ${NAME}, ${env:NAME}, or $NAME.
var reference = regexp.MustCompile(`^\$(\{(env:)?[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)

// Reports whether an env var or header value is a literal secret rather than a variable reference.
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

// ServerOf parses a standard MCP server map (command/args/env/cwd or url/headers, enabled/disabled, timeout),
// separating literal secrets from plain values. Returns false if neither command nor url is present.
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
		// Split unquoted single-string commands into command and arguments.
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
		// Treat timeouts above 600 as milliseconds, matching common agent configs.
		if timeout > 600 {
			timeout /= 1000
		}
		server.Timeout = timeout
	}
	return server, true
}

// ServersOf parses a map of named MCP server entries, sorted by name.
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

// ServerThing wraps a Server as an importable Thing.
func ServerThing(server Server, from, option string) Thing {
	return Thing{Key: "server/" + Slug(server.Name, "server"), Title: "MCP server " + server.Name, From: from, Option: option, Value: server}
}
