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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Handover summarizes MCP server delegation and Codex plugin status for a thread or profile.
type Handover struct {
	Handed  []HandedServer // Delegated servers: icebath name, Codex name, omitted options.
	Kept    []KeptServer   // Servers managed by icebath and why.
	Owned   []string       // Server names configured directly in Codex's config.toml.
	Ready   []string       // Enabled and available Codex plugin IDs.
	Off     []Plugin       // Installed plugins disabled because Codex marked them unavailable.
	Problem string         // Error message if plugins or config.toml could not be read.
}

// HandedServer describes a profile MCP server delegated to Codex.
type HandedServer struct {
	Name, Codex string
	Dropped     []string
}

// KeptServer describes a profile MCP server retained by icebath and why.
type KeptServer struct{ Name, Reason string }

// handover stores computed thread MCP configuration, withheld tool server names, and the user-facing report.
type handover struct {
	config   map[string]any
	withheld map[string]bool
	report   Handover
}

// handover computes MCP server thread configuration and delegation reports for the profile.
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
	// Omit disabled servers from the handover report since they do not run anywhere.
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
	// Preserve valid bare server names first so generated suffixes never collide with an explicit name.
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
		// Leave disabled servers off without withholding tools or checking startup status.
		if !server.Enabled {
			continue
		}
		h.withheld[server.Name] = true
		h.report.Handed = append(h.report.Handed, HandedServer{Name: server.Name, Codex: names[i], Dropped: server.Dropped})
	}
	return h
}

// Handover returns the current MCP server delegation and Codex plugin status for the profile and optional session.
func (c *Codex) Handover(ctx context.Context, cfg *config.Config, session, folder string) (Handover, error) {
	report := c.takenBack(cfg.Profile(), session, c.handover(ctx, cfg, folder)).report
	listed, err := c.pluginsListed(ctx, cfg)
	if err != nil {
		return report, fmt.Errorf("Failed to list Codex plugins: %s", strs.Sentence(err.Error()))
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

// takenBack moves session-reclaimed MCP servers into Kept (removing from Handed) when their configuration has not changed.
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

// HandAgain clears reclaimed MCP server state so Codex retries them on the next message.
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

// pluginsListed queries a short-lived app server for installed Codex plugins without triggering binary installation.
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

// codexEntry converts a delegated MCP server definition into Codex mcp_servers config keys.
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
	// Pass empty enabled_tools slices explicitly because they disable all tools on the server.
	if server.Include != nil {
		entry["enabled_tools"] = server.Include
	}
	if len(server.Exclude) > 0 {
		entry["disabled_tools"] = server.Exclude
	}
	return entry
}

// codexName sanitizes name into a unique bare TOML key not present in taken and marks it as taken.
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

// codexSafe replaces characters disallowed in Codex server names with underscores.
func codexSafe(name string) string {
	return strings.Map(func(r rune) rune {
		if bareRune(r) {
			return r
		}
		return '_'
	}, name)
}

// bareRune reports whether r is valid in a bare TOML key.
func bareRune(r rune) bool {
	return r == '_' || r == '-' || '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
}

// codexServers returns MCP server names declared in Codex's config.toml along with any read or parse error message.
func codexServers(home string) (map[string]bool, string) {
	path := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ""
	case err != nil:
		return nil, fmt.Sprintf("Failed to read Codex settings in %s, so profile servers may shadow Codex servers: %s",
			path, strs.Sentence(err.Error()))
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var read map[string]any
	if err := toml.Unmarshal(data, &read); err != nil {
		return headerServers(string(data)), fmt.Sprintf("Codex settings in %s contain invalid TOML, which may prevent Codex from starting: %s", path,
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

// headerServers scans config.toml table headers for [mcp_servers.<name>] declarations as a fallback on parse errors.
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

// tomlKey parses a bare or quoted TOML key segment from the start of text and returns the key plus remaining text.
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
