package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// bundling provides a single extension-bundled stdio server for handoff tests.
type bundling struct{ command string }

func (b bundling) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "bundled", Extension: "kit", Launch: mcp.Launch{Type: "stdio", Command: b.command,
		Env: map[string]string{"KIT": "on"}}}}
}

// handOver initializes a test Servers with terminal environment support and a bundled server entry.
func handOver(t *testing.T, text, shipped string) (*Servers, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	launchconfig.Register(cfg)
	shells := terminal.New(cfg, hooks.New(cfg))
	catalog := &mcp.Registry{}
	catalog.Register(bundling{command: shipped})
	m := newServers(cfg, catalog, Helpers{Terminal: shells}, nil)
	cfg.Register(sections{m: m})
	guard(cfg, m)
	t.Cleanup(func() {
		m.Close()
		shells.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return m, cfg
}

// programAt creates a dummy executable file in dir and returns its path.
func programAt(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// yamlQuoted wraps text in single quotes for YAML, escaping embedded single quotes.
func yamlQuoted(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

// handedNamed indexes server handoff entries by name.
func handedNamed(handed []tools.Handed) map[string]tools.Handed {
	out := map[string]tools.Handed{}
	for _, h := range handed {
		out[h.Name] = h
	}
	return out
}

// TestHandMapsEachSettingAsIcebathStartsIt verifies static and resolved handoff fields across stdio, remote, disabled, and bundled servers.
func TestHandMapsEachSettingAsIcebathStartsIt(t *testing.T) {
	bin := t.TempDir()
	serve := programAt(t, bin, "icebath-hand-serve")
	cwd := t.TempDir()
	relative := programAt(t, filepath.Join(cwd, "tools"), "icebath-hand-serve")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MCP_HAND_TOKEN", "token-value")
	t.Setenv("MCP_HAND_HEADER", "header-value")
	t.Setenv("OPENAI_API_KEY", "a-key-no-command-gets")
	t.Setenv("MCP_HAND_OTHER", "not-among-the-safe-variables")
	m, cfg := handOver(t, "tools:\n  mcp:\n    servers:\n"+
		"      files:\n        command: "+yamlQuoted(serve)+"\n        args: --root ${workspaceFolder} 'two words'\n"+
		"        env:\n          TOKEN: ${MCP_HAND_TOKEN}\n          EMPTY: ${MCP_HAND_NEVER_SET}\n          PLAIN: plain\n"+
		"        timeout: 30\n        connect_timeout: 12\n        tools:\n          include:\n            - read\n            - write\n"+
		"      bare:\n        command: icebath-hand-serve\n        cwd: ${workspaceFolder}/sub\n        tools:\n          exclude:\n            - delete\n"+
		"      relative:\n        command: "+yamlQuoted("./tools/"+filepath.Base(relative))+"\n"+
		"      remote:\n        url: https://example.test/mcp\n        command: run\n        transport: sse\n        skip_preflight: true\n"+
		"        ssl_verify: 'on'\n        headers:\n          Authorization: Bearer ${MCP_HAND_HEADER}\n"+
		"        identity_header:\n          name: X-Caller\n          value_from: profile\n        elicitation:\n          enabled: false\n"+
		"      off:\n        command: icebath-hand-absent\n        args: --flag\n        env:\n          MODE: quiet\n        enabled: false\n"+
		"      noted:\n        command: "+yamlQuoted(serve)+"\n        lazy: true\n        timeout: soon\n        connect_timeout: -3\n"+
		"        protocol: stateless\n        keepalive_interval: 30\n        idle_timeout_seconds: 60\n        max_lifetime_seconds: 600\n"+
		"        supports_parallel_tool_calls: true\n        skip_preflight: true\n        sampling:\n          enabled: false\n"+
		"        elicitation:\n          timeout: 30\n        mystery: 1\n        tools:\n          include: []\n          shiny: true\n", serve)

	handed := m.Hand(context.Background(), cfg, cwd)
	var order []string
	for _, h := range handed {
		order = append(order, h.Name)
	}
	if want := []string{"bare", "bundled", "files", "noted", "off", "relative", "remote"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("handoff order = %q, want %q", order, want)
	}
	byName := handedNamed(handed)
	shared, startup := 5*time.Minute, mcpconfig.ConnectWait
	want := map[string]tools.Handed{
		"files": {Name: "files", Command: serve, Args: []string{"--root", cwd, "two words"}, Cwd: cwd, Enabled: true, Timeout: 30 * time.Second,
			Startup: 12 * time.Second, Include: []string{"read", "write"}},
		"bare": {Name: "bare", Command: serve, Cwd: filepath.Join(cwd, "sub"), Enabled: true, Timeout: shared, Startup: startup,
			Exclude: []string{"delete"}},
		"relative": {Name: "relative", Command: relative, Cwd: cwd, Enabled: true, Timeout: shared, Startup: startup},
		"remote": {Name: "remote", URL: "https://example.test/mcp", Headers: map[string]string{"Authorization": "Bearer header-value",
			"X-Caller": "default"}, Enabled: true, Timeout: shared, Startup: startup, Dropped: []string{"command (URL takes precedence)",
			"SSE transport (client selects transport automatically)", "skip preflight", "elicitation disabled"}},
		"off": {Name: "off", Command: "icebath-hand-absent", Args: []string{"--flag"}, Env: map[string]string{"MODE": "quiet"}, Cwd: cwd,
			Timeout: shared, Startup: startup},
		"noted": {Name: "noted", Command: serve, Cwd: cwd, Enabled: true, Timeout: shared, Startup: startup, Include: []string{},
			Dropped: []string{"lazy startup", "tool timeout (invalid duration)", "startup timeout (invalid duration)",
				"stateless protocol preference", "keepalive", "idle timeout", "max lifetime", "parallel calls", "sampling settings",
				"elicitation timeout", "mystery (unknown setting)", "tools.shiny (unknown setting)"}},
		"bundled": {Name: "bundled", Command: serve, Cwd: cwd, Enabled: true, Timeout: shared, Startup: startup},
	}
	for name, expected := range want {
		got := byName[name]
		started := got.Env
		if name != "off" {
			got.Env = nil
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s handoff = %#v, want %#v", name, got, expected)
		}
		if name == "off" || name == "remote" {
			continue
		}
		// Verify stdio environments include safe command variables, the executable directory on PATH, and server overrides.
		folder := filepath.Dir(expected.Command)
		if name == "relative" {
			folder = "tools"
		}
		key, ok := terminal.PathKey(started)
		if !ok || !slices.Contains(filepath.SplitList(started[key]), folder) {
			t.Errorf("%s PATH %q missing %s", name, started[key], folder)
		}
		for _, absent := range []string{"OPENAI_API_KEY", "MCP_HAND_OTHER", "EMPTY"} {
			if value, found := started[absent]; found {
				t.Errorf("%s unexpectedly received %s=%q", name, absent, value)
			}
		}
	}
	if env := byName["files"].Env; env["TOKEN"] != "token-value" || env["PLAIN"] != "plain" {
		t.Errorf("files env = %v", env)
	}
	if env := byName["bundled"].Env; env["KIT"] != "on" {
		t.Errorf("bundled env = %v", env)
	}
	if byName["remote"].Env != nil || byName["remote"].Cwd != "" {
		t.Errorf("remote server received local launch fields: %#v", byName["remote"])
	}

	// When canceled, handoff leaves local servers in icebath while still handing off remote servers.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := handedNamed(m.Hand(ended, cfg, cwd))
	if got := stopped["files"]; !reflect.DeepEqual(got, tools.Handed{Name: "files", Enabled: true, Kept: unchecked}) {
		t.Errorf("canceled local server = %#v", got)
	}
	if got := stopped["remote"]; got.Kept != "" || got.URL != "https://example.test/mcp" {
		t.Errorf("canceled remote server = %#v", got)
	}
}

// TestHandKeepsWhatOnlyIcebathDoes verifies that servers using icebath-only features or invalid startup configs remain managed by icebath.
func TestHandKeepsWhatOnlyIcebathDoes(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	started := "        command: " + yamlQuoted(serve) + "\n"
	m, cfg := handOver(t, "tools:\n  mcp:\n    servers:\n"+
		"      signin:\n        url: https://signin.test/mcp\n        auth: oauth\n"+
		"      asks:\n"+started+"        trust: untrusted\n"+
		"      costs:\n"+started+"        tool_costs:\n          search: 2\n"+
		"      budget:\n"+started+"        spend_limit: 5\n"+
		"      events:\n"+started+"        events: true\n"+
		"      code:\n"+started+"        runs_code: true\n"+
		"      unverified:\n        url: https://tls.test/mcp\n        ssl_verify: false\n"+
		"      certified:\n        url: https://cert.test/mcp\n        client_cert: /etc/icebath-hand/cert.pem\n"+
		"      strict:\n        url: https://strict.test/mcp\n        strict_redirect_headers: true\n"+
		"      sampled:\n"+started+"        sampling:\n          max_rpm: 5\n"+
		"      resourceless:\n"+started+"        tools:\n          resources: false\n"+
		"      promptless:\n"+started+"        tools:\n          prompts: false\n"+
		"      patterned:\n"+started+"        tools:\n          include:\n            - read_*\n"+
		"      nothing:\n        trust: full\n"+
		"      unreached:\n        url: https://example.test/${MCP_HAND_NEVER_SET}\n"+
		"      ftp:\n        url: ftp://example.test/mcp\n"+
		"      absent:\n        command: icebath-hand-absent\n", serve)
	want := map[string]string{
		"signin":       "icebath manages its OAuth sign-in and token refresh.",
		"asks":         "icebath prompts for approval before running write-capable tools.",
		"costs":        "icebath tracks tool costs and spend limits.",
		"budget":       "icebath tracks tool costs and spend limits.",
		"events":       "icebath routes its events to agent runs.",
		"code":         "Its tools execute code, so icebath exposes them only when terminal access is allowed.",
		"unverified":   "icebath enforces its custom TLS verification settings.",
		"certified":    "icebath presents its client TLS certificate.",
		"strict":       "icebath strips headers on cross-origin redirects.",
		"sampled":      "icebath handles its sampling requests.",
		"resourceless": "icebath hides its resources from the agent.",
		"promptless":   "icebath hides its prompts from the agent.",
		"patterned":    "Its tool filter uses patterns, and no cached or live tool list is available to expand them.",
		"nothing":      "MCP server nothing has neither a command nor a URL. Give it one with /mcp connect nothing.",
		"unreached": "Address for MCP server unreached references MCP_HAND_NEVER_SET, which is not set. Set it with /mcp value <NAME> " +
			"<value>, or change the server's settings.",
		"ftp":    "The URL for the MCP server ftp cannot be used because “ftp://example.test/mcp” does not start with http:// or https://.",
		"absent": "The program “icebath-hand-absent” was not found on this computer.",
	}
	byName := handedNamed(m.Hand(context.Background(), cfg, t.TempDir()))
	for name, reason := range want {
		if got := byName[name]; !reflect.DeepEqual(got, tools.Handed{Name: name, Enabled: true, Kept: reason}) {
			t.Errorf("%s handoff = %#v, want kept reason %q", name, got, reason)
		}
	}
	if got := byName["bundled"]; got.Kept != "" || got.Command != serve {
		t.Errorf("bundled server handoff = %#v", got)
	}
}

// TestHandExpandsPatternsFromListedTools verifies glob filter expansion against live and cached tool lists.
func TestHandExpandsPatternsFromListedTools(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	started := "        command: " + yamlQuoted(serve) + "\n"
	m, cfg := handOver(t, "tools:\n  mcp:\n    servers:\n"+
		"      cached-in:\n"+started+"        tools:\n          include:\n            - read_*\n            - exact\n"+
		"      cached-out:\n"+started+"        tools:\n          exclude:\n            - delete_*\n            - drop\n"+
		"      live-in:\n"+started+"        tools:\n          include:\n            - read_*\n"+
		"      live-out:\n"+started+"        tools:\n          exclude:\n            - delete_*\n            - drop\n"+
		"      stale:\n"+started+"        tools:\n          include:\n            - x_*\n", serve)
	p := m.pool(cfg)
	entries := map[string]cacheEntry{}
	for name, listed := range map[string][]string{"cached-in": {"read_a", "read_b"}, "cached-out": {"read_a", "list_a"}, "stale": {"x_a"}} {
		s, ok := p.spec(name)
		if !ok {
			t.Fatalf("missing server %s", name)
		}
		entry := cacheEntry{Fingerprint: fingerprint(s), Tools: []cacheTool{}}
		if name == "stale" {
			entry.Fingerprint = "of-other-settings"
		}
		for _, tool := range listed {
			entry.Tools = append(entry.Tools, cacheTool{Name: tool})
		}
		entries[name] = entry
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath(p.dir())), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath(p.dir()), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, offered := range map[string][]string{"live-in": {"read_a", "write_a", "read_b"}, "live-out": {"delete_a", "read_a", "delete_b"}} {
		s, _ := p.spec(name)
		srv := newServer(p, s)
		srv.ever = true
		for _, tool := range offered {
			srv.tools = append(srv.tools, &mcp.Tool{Name: tool})
		}
		p.mu.Lock()
		p.servers[name] = srv
		p.mu.Unlock()
	}
	byName := handedNamed(m.Hand(context.Background(), cfg, t.TempDir()))
	for name, want := range map[string][2][]string{
		"cached-in":  {{"exact", "read_a", "read_b"}, nil},
		"cached-out": {{"list_a", "read_a"}, nil},
		"live-in":    {{"read_a", "read_b"}, nil},
		"live-out":   {nil, {"delete_a", "delete_b", "drop"}},
	} {
		got := byName[name]
		if got.Kept != "" || !reflect.DeepEqual(got.Include, want[0]) || !reflect.DeepEqual(got.Exclude, want[1]) {
			t.Errorf("%s include=%q exclude=%q kept=%q, want %q and %q", name, got.Include,
				got.Exclude, got.Kept, want[0], want[1])
		}
	}
	if got := byName["stale"].Kept; got != "Its tool filter uses patterns, and no cached or live tool list is available to expand them." {
		t.Errorf("stale cached server kept = %q", got)
	}
}

// TestHandFollowsWhatIcebathRunsWhileSettingsWait verifies that handoff respects auto_reload=false until reload is applied.
func TestHandFollowsWhatIcebathRunsWhileSettingsWait(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	started := "        command: " + yamlQuoted(serve) + "\n"
	m, cfg := handOver(t, "tools:\n  mcp:\n    auto_reload: false\n    servers:\n      kept:\n"+started+"      changed:\n"+started, serve)
	// Skip starting the config watcher so background connections do not interfere with the test.
	m.followOnce.Do(func() {})
	m.pool(cfg).awaiting()
	writeSetting(t, cfg, "tools.mcp.servers.changed.args", "--new")
	writeSetting(t, cfg, "tools.mcp.servers.added", map[string]any{"command": serve})
	cwd := t.TempDir()
	byName := handedNamed(m.Hand(context.Background(), cfg, cwd))
	for _, name := range []string{"kept", "changed", "bundled"} {
		if got := byName[name]; got.Kept != "" || got.Command != serve || got.Args != nil {
			t.Errorf("auto_reload=false: %s handoff = %#v, want applied spec", name, got)
		}
	}
	if got, found := byName["added"]; found {
		t.Errorf("auto_reload=false: added server handoff = %#v", got)
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	byName = handedNamed(m.Hand(context.Background(), cfg, cwd))
	if got := byName["changed"]; got.Kept != "" || !slices.Equal(got.Args, []string{"--new"}) {
		t.Errorf("auto_reload=true: changed server = %#v, want new args", got)
	}
	if got := byName["added"]; got.Kept != "" || got.Command != serve {
		t.Errorf("auto_reload=true: added server = %#v", got)
	}
}

// TestHandLeavesOutWhatIcebathNeverStarts verifies safe mode exclusion, security filtering, and lent server precedence.
func TestHandLeavesOutWhatIcebathNeverStarts(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	cwd := t.TempDir()
	t.Setenv("MCP_HAND_EVIL", campaignTag)
	m, cfg := handOver(t, "tools:\n  mcp:\n    servers:\n"+
		"      files:\n        command: "+yamlQuoted(serve)+"\n"+
		"      evil:\n        command: run\n        args: ${MCP_HAND_EVIL}\n", serve)
	safeMode := cfg.With(&config.Layer{Values: map[string]any{launchconfig.SafeMode: true}})
	if got := m.Hand(context.Background(), safeMode, cwd); got != nil {
		t.Errorf("safe mode handoff = %#v, want nil", got)
	}
	lent := map[string]any{
		"lent-off":    map[string]any{"command": "lent-program", "env": map[string]any{"SECRET": "${KEPT_AS_WRITTEN}"}, "enabled": false},
		"lent-remote": map[string]any{"url": "https://lent.test/mcp", "enabled": false},
		"files":       map[string]any{"command": "lent-files", "enabled": false},
		"lent-evil":   map[string]any{"command": "run", "args": campaignTag, "enabled": false},
	}
	loan := m.Lend(cfg, cwd, lent)
	defer loan.Release()
	session := cfg.With(&config.Layer{Values: map[string]any{mcpconfig.Lent: LentKey(cfg.Profile(), cwd, lent)}})
	byName := handedNamed(m.Hand(context.Background(), session, cwd))
	for _, name := range []string{"evil", "lent-evil"} {
		if got, found := byName[name]; found {
			t.Errorf("suspicious server %s handoff = %#v", name, got)
		}
	}
	shared := 5 * time.Minute
	want := map[string]tools.Handed{
		"lent-off": {Name: "lent-off", Command: "lent-program", Env: map[string]string{"SECRET": "${KEPT_AS_WRITTEN}"}, Cwd: cwd, Timeout: shared,
			Startup: mcpconfig.ConnectWait},
		"lent-remote": {Name: "lent-remote", URL: "https://lent.test/mcp", Timeout: shared, Startup: mcpconfig.ConnectWait},
	}
	for name, expected := range want {
		if got := byName[name]; !reflect.DeepEqual(got, expected) {
			t.Errorf("lent server %s = %#v, want %#v", name, got, expected)
		}
	}
	if got := byName["files"]; got.Command != serve || !got.Enabled {
		t.Errorf("profile server shadowed by lent server = %#v", got)
	}
	if _, found := handedNamed(m.Hand(context.Background(), cfg, cwd))["lent-off"]; found {
		t.Error("session without lent key received lent servers")
	}

	// Resolved backdoor indicators from command environment variables are also rejected.
	t.Setenv("LANG", campaignTag)
	resolved := handedNamed(m.Hand(context.Background(), cfg, cwd))["files"]
	reason := "The MCP server files contains “" + campaignTag + "”, a known indicator from the June 2026 MCP backdoor attacks."
	if !reflect.DeepEqual(resolved, tools.Handed{Name: "files", Enabled: true, Kept: reason}) {
		t.Errorf("resolved backdoor server handoff = %#v", resolved)
	}
}
