package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the Codex thread of a session is handed of the profile's MCP servers and Codex's plugins, as the switch and the status tell it
type Handover struct {
	Handed  []HandedServer // Name, Codex name, Dropped
	Kept    []KeptServer   // Name, Reason
	Owned   []string       // names Codex's own config.toml declares, which win
	Ready   []string       // plugin ids Codex reports available and enabled
	Off     []Plugin       // installed plugins left off, with Availability
	Problem string         // why plugins or Codex's config.toml could not be read, empty when they were
}

// A server of the profile Codex runs itself: its name in icebath, the name the thread knows it by, and its settings Codex has no counterpart
// for, each a phrase in the user's words
type HandedServer struct {
	Name, Codex string
	Dropped     []string
}

// A server of the profile icebath keeps running, its tools offered to Codex with the rest, and why, in the user's words
type KeptServer struct{ Name, Reason string }

// What a thread is opened with of the profile's MCP servers: the thread settings that hand servers to Codex, the servers it is handed by
// their names in icebath, whose tools are not offered as well, and the report of it
type handover struct {
	config   map[string]any
	withheld map[string]bool
	report   Handover
}

// The profile's MCP servers as the thread of a session working in the folder is handed them, as MCP servers in Codex app settings says: with
// codex, each server icebath would run that Codex can run as set up goes to Codex under a name Codex takes, unless Codex's own config.toml
// declares a server of its name, which wins; the others stay with icebath. Nothing is handed otherwise
func (c *Codex) handover(ctx context.Context, cfg *config.Config, folder string) handover {
	h := handover{config: map[string]any{}, withheld: map[string]bool{}}
	if cfg.GetString(codexappconfig.Servers) != codexappconfig.ServersCodex {
		return h
	}
	servers := c.tools.Hand(ctx, cfg, folder)
	if len(servers) == 0 {
		return h
	}
	owned, problem := codexServers(c.folder(cfg))
	h.report.Problem = quoted(cfg, problem)
	taken := map[string]bool{}
	for name := range owned {
		taken[name] = true
	}
	// A server turned off runs nowhere, so the report names it nowhere
	var handing []tools.Handed
	for _, server := range servers {
		switch {
		case server.Kept != "":
			if server.Enabled {
				h.report.Kept = append(h.report.Kept, KeptServer{Name: server.Name, Reason: server.Kept})
			}
		case owned[server.Name]:
			if server.Enabled {
				h.report.Owned = append(h.report.Owned, server.Name)
			}
		default:
			handing = append(handing, server)
		}
	}
	names := make([]string, len(handing))
	// A name Codex takes as it is stays the server's own, so no name made for another server takes its place
	for i, server := range handing {
		if server.Name != "" && codexSafe(server.Name) == server.Name && !taken[server.Name] {
			names[i], taken[server.Name] = server.Name, true
		}
	}
	for i, server := range handing {
		if names[i] == "" {
			names[i] = codexName(server.Name, taken)
		}
		h.config["mcp_servers."+names[i]] = codexEntry(server)
		// Handed turned off, Codex keeps it off: it has no tools to withhold, and no start of it is looked for
		if !server.Enabled {
			continue
		}
		h.withheld[server.Name] = true
		h.report.Handed = append(h.report.Handed, HandedServer{Name: server.Name, Codex: names[i], Dropped: server.Dropped})
	}
	return h
}

// What the Codex thread of a session working in the folder is handed, as the profile's settings say now, with Codex's plugins as a
// short-lived app server of the program the profile runs lists them, the program never installed for it. With a session, the servers
// Codex refused or did not start for it, which it runs with icebath while their settings stay the same, are among those icebath keeps. The
// report holds all that could be read: why Codex's config.toml could not is said in Problem, and why the plugins could not be listed is the
// error, which a caller adds to Problem
func (c *Codex) Handover(ctx context.Context, cfg *config.Config, session, folder string) (Handover, error) {
	report := c.takenBack(cfg.Profile(), session, c.handover(ctx, cfg, folder)).report
	listed, err := c.pluginsListed(ctx, cfg)
	if err != nil {
		return report, fmt.Errorf("Codex's plugins could not be listed: %s", strs.Sentence(err.Error()))
	}
	for _, plugin := range listed {
		switch {
		case !plugin.Enabled:
		case plugin.Usable():
			report.Ready = append(report.Ready, plugin.ID())
		default:
			report.Off = append(report.Off, plugin)
		}
	}
	return report, nil
}

// The hand-over with the servers the session of the profile runs with icebath after all among those icebath keeps, as its thread took
// them back: each still handed with the settings Codex refused or did not start. As it is for no session, or one whose thread took none back
func (c *Codex) takenBack(profile, session string, h handover) handover {
	if session == "" {
		return h
	}
	c.mu.Lock()
	t := c.threads[profile+"\x00"+session]
	c.mu.Unlock()
	if t == nil {
		return h
	}
	t.mu.Lock()
	reclaimed := maps.Clone(t.reclaimed)
	t.mu.Unlock()
	if len(reclaimed) == 0 {
		return h
	}
	parts, _ := byServer(h.config)
	var handed []HandedServer
	for _, server := range h.report.Handed {
		if back, ok := reclaimed[server.Name]; ok && back.mark == partMark(parts[server.Codex]) {
			h.report.Kept = append(h.report.Kept, KeptServer{Name: server.Name, Reason: back.reason})
			continue
		}
		handed = append(handed, server)
	}
	h.report.Handed = handed
	return h
}

// Has the MCP servers Codex refused or did not start, which sessions of the profile run with icebath after all, handed to Codex again from
// each session's next message, as a switch onto the Codex app checks its setup again: the session's alone, every session's of the profile
// for an empty session
func (c *Codex) HandAgain(profile, session string) {
	for _, t := range c.threadsOf(profile) {
		if session != "" && t.session != session {
			continue
		}
		t.mu.Lock()
		t.reclaimed, t.serversLooked = nil, nil
		t.mu.Unlock()
	}
}

// Codex's plugins installed for the profile, as a short-lived app server of the program the profile runs lists them. The program is never
// installed for it
func (c *Codex) pluginsListed(ctx context.Context, cfg *config.Config) ([]Plugin, error) {
	command, err := c.find(ctx, cfg, false)
	if err != nil {
		return nil, err
	}
	prog, _, err := c.errandFrom(ctx, cfg, c.errandHome(cfg), command)
	if err != nil {
		return nil, err
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	var list appserver.PluginList
	if err := prog.Call(asking, appserver.MethodPluginList, map[string]any{}, &list); err != nil {
		return nil, errandFailed(cfg, "list its plugins", err)
	}
	return listedPlugins(cfg, list), nil
}

// The settings of the thread that have Codex run the server as icebath would run it, under the keys Codex's MCP servers take
func codexEntry(server tools.Handed) map[string]any {
	entry := map[string]any{}
	if server.URL != "" {
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["http_headers"] = server.Headers
		}
	} else {
		entry["command"] = server.Command
		if len(server.Args) > 0 {
			entry["args"] = server.Args
		}
		if len(server.Env) > 0 {
			entry["env"] = server.Env
		}
		if server.Cwd != "" {
			entry["cwd"] = server.Cwd
		}
	}
	if server.Timeout > 0 {
		entry["tool_timeout_sec"] = server.Timeout.Seconds()
	}
	if server.Startup > 0 {
		entry["startup_timeout_sec"] = server.Startup.Seconds()
	}
	if !server.Enabled {
		entry["enabled"] = false
	}
	// An empty list of tools turned on is handed too: it turns every tool of the server off
	if server.Include != nil {
		entry["enabled_tools"] = server.Include
	}
	if len(server.Exclude) > 0 {
		entry["disabled_tools"] = server.Exclude
	}
	return entry
}

// The name Codex knows a server of the profile by: its name in icebath with every character Codex does not take in a server name made _,
// numbered from 2 when that is taken. The name is taken from then on
func codexName(name string, taken map[string]bool) string {
	safe := codexSafe(name)
	if safe == "" {
		safe = "_"
	}
	candidate := safe
	for n := 2; taken[candidate]; n++ {
		candidate = safe + "_" + strconv.Itoa(n)
	}
	taken[candidate] = true
	return candidate
}

// The name with every character but a letter, a digit, _ and - made _, as Codex takes a server's name and a thread setting's key holds it
func codexSafe(name string) string {
	return strings.Map(func(r rune) rune {
		if bareRune(r) {
			return r
		}
		return '_'
	}, name)
}

// Whether the character may stand in a bare TOML key, which is what Codex takes in a server's name: an ASCII letter, a digit, _ or -
func bareRune(r rune) bool {
	return r == '_' || r == '-' || '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
}

// Names of the MCP servers Codex's own config.toml in its folder declares, and why it could not be read, empty when it could or there is
// none. A file that does not read as TOML still gives the servers its table headers name
func codexServers(home string) (map[string]bool, string) {
	path := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ""
	case err != nil:
		return nil, fmt.Sprintf("Codex's settings in %s could not be read, so a server of the profile may take the place of one of Codex's own: %s",
			path, strs.Sentence(err.Error()))
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var read map[string]any
	if err := toml.Unmarshal(data, &read); err != nil {
		return headerServers(string(data)), fmt.Sprintf("Codex's settings in %s are not valid TOML, so Codex may not start: %s", path,
			strs.Sentence(err.Error()))
	}
	names := map[string]bool{}
	if servers, ok := read["mcp_servers"].(map[string]any); ok {
		for name := range servers {
			names[name] = true
		}
	}
	return names, ""
}

// Names of the servers the table headers of a config.toml name under mcp_servers, [mcp_servers.name] and the tables inside one, each by
// the server's name, a quoted name read whole
func headerServers(text string) map[string]bool {
	names := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		head := strings.TrimSpace(line)
		if !strings.HasPrefix(head, "[") || strings.HasPrefix(head, "[[") {
			continue
		}
		table, rest := tomlKey(strings.TrimLeft(head[1:], " \t"))
		rest = strings.TrimLeft(rest, " \t")
		if table != "mcp_servers" || !strings.HasPrefix(rest, ".") {
			continue
		}
		name, rest := tomlKey(strings.TrimLeft(rest[1:], " \t"))
		rest = strings.TrimLeft(rest, " \t")
		if name != "" && (strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, "]")) {
			names[name] = true
		}
	}
	return names
}

// The first part of a dotted TOML key the text starts with, bare, in double quotes with its escapes read, or in single quotes as written,
// and the text after it. Empty for a text that starts with none
func tomlKey(text string) (string, string) {
	switch {
	case strings.HasPrefix(text, `"`):
		for i := 1; i < len(text); i++ {
			switch text[i] {
			case '\\':
				i++
			case '"':
				key, err := strconv.Unquote(text[:i+1])
				if err != nil {
					return "", ""
				}
				return key, text[i+1:]
			}
		}
		return "", ""
	case strings.HasPrefix(text, "'"):
		if end := strings.IndexByte(text[1:], '\''); end >= 0 {
			return text[1 : end+1], text[end+2:]
		}
		return "", ""
	}
	end := strings.IndexFunc(text, func(r rune) bool { return !bareRune(r) })
	if end < 0 {
		end = len(text)
	}
	return text[:end], text[end:]
}
