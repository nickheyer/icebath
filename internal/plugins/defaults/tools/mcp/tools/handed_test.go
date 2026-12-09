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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Catalog of one server an extension ships, started by the program given
type bundling struct{ command string }

func (b bundling) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "bundled", Extension: "kit", Launch: mcp.Launch{Type: "stdio", Command: b.command,
		Env: map[string]string{"KIT": "on"}}}}
}

// Manager of the servers the settings file of a profile holds, written as managed writes it, with a terminal whose environment of the
// profile's commands the servers started on this computer get and an extension that ships a server the program given starts. The manager
// and the settings
func handOver(t *testing.T, text, shipped string) (*Manager, *config.Config) {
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
	m := newManager(cfg, catalog, Helpers{Terminal: shells}, nil)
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

// Writes a program into the folder, with the ending Windows runs programs by, and returns its path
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

// Text as a YAML file holds it, quoted so a Windows path keeps its backslashes
func yamlQuoted(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

// The servers handed over, by name
func handedNamed(handed []tools.Handed) map[string]tools.Handed {
	out := map[string]tools.Handed{}
	for _, h := range handed {
		out[h.Name] = h
	}
	return out
}

// Each server is handed over as icebath starts it, setting by setting against upstream _translate_one_server: a server started on this
// computer with its program found where icebath's start finds it, its arguments, the safe part of the profile's command environment under
// its own variables with a reference that renders to nothing left out, the folder it starts in, its timeouts and its tool filter; a server
// reached at an address with its headers and identity header; a server that is off as it is written; the settings no other program has
// named as left out, those that are no server setting among them; and a server an extension ships beside the profile's own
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
		t.Fatalf("the servers are handed over in the order %q, want %q", order, want)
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
			"X-Caller": "default"}, Enabled: true, Timeout: shared, Startup: startup, Dropped: []string{"command, as the address is used",
			"SSE transport, as the program picks the transport itself", "skips the first response check", "questions turned off"}},
		"off": {Name: "off", Command: "icebath-hand-absent", Args: []string{"--flag"}, Env: map[string]string{"MODE": "quiet"}, Cwd: cwd,
			Timeout: shared, Startup: startup},
		"noted": {Name: "noted", Command: serve, Cwd: cwd, Enabled: true, Timeout: shared, Startup: startup, Include: []string{},
			Dropped: []string{"starts on demand", "tool timeout, which is not a length of time", "startup timeout, which is not a length of time",
				"stateless protocol first", "keepalive", "stops when idle", "restarts after its lifetime", "parallel calls", "model requests",
				"question timeout", "mystery (not a server setting)", "tools.shiny (not a server setting)"}},
		"bundled": {Name: "bundled", Command: serve, Cwd: cwd, Enabled: true, Timeout: shared, Startup: startup},
	}
	for name, expected := range want {
		got := byName[name]
		started := got.Env
		if name != "off" {
			got.Env = nil
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s is handed over as %#v, want %#v", name, got, expected)
		}
		if name == "off" || name == "remote" {
			continue
		}
		// The environment of a server started here is the one icebath starts it with: the safe variables of the profile's commands, the
		// folder of its program on PATH as its settings name it, and its own variables over them
		folder := filepath.Dir(expected.Command)
		if name == "relative" {
			folder = "tools"
		}
		key, ok := terminal.PathKey(started)
		if !ok || !slices.Contains(filepath.SplitList(started[key]), folder) {
			t.Errorf("%s is handed the search path %q, which lacks the folder %s of its program", name, started[key], folder)
		}
		for _, absent := range []string{"OPENAI_API_KEY", "MCP_HAND_OTHER", "EMPTY"} {
			if value, found := started[absent]; found {
				t.Errorf("%s is handed %s=%q, which icebath never gives it", name, absent, value)
			}
		}
	}
	if env := byName["files"].Env; env["TOKEN"] != "token-value" || env["PLAIN"] != "plain" {
		t.Errorf("the server's own variables are handed over as %v", env)
	}
	if env := byName["bundled"].Env; env["KIT"] != "on" {
		t.Errorf("the variables of the server an extension ships are handed over as %v", env)
	}
	if byName["remote"].Env != nil || byName["remote"].Cwd != "" {
		t.Errorf("a server reached at an address is handed a start: %#v", byName["remote"])
	}

	// A request that ended before the starts were resolved keeps every server started here with icebath, while one reached at an address
	// needs no start
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := handedNamed(m.Hand(ended, cfg, cwd))
	if got := stopped["files"]; !reflect.DeepEqual(got, tools.Handed{Name: "files", Enabled: true, Kept: unchecked}) {
		t.Errorf("with the request ended, a server started here is handed over as %#v", got)
	}
	if got := stopped["remote"]; got.Kept != "" || got.URL != "https://example.test/mcp" {
		t.Errorf("with the request ended, a server reached at an address is handed over as %#v", got)
	}
}

// A server whose settings turn on what only icebath does, or that can't start as set up, stays with icebath and says why, nothing more of it
// handed over: a sign-in icebath keeps, asking before changes, counted costs, events, code that goes with the terminal, its own TLS and
// redirect rules, model requests, resources and prompts kept from the agent, a tool filter of patterns with no list of the server's tools,
// no command and no address, an unset reference, an address that is not one, and a program that is not there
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
		"signin":       "icebath signs in to it and keeps the sign-in current.",
		"asks":         "icebath asks you before each of its tools that can make changes.",
		"costs":        "icebath counts what its tools cost.",
		"budget":       "icebath counts what its tools cost.",
		"events":       "Its events start agent runs through icebath.",
		"code":         "Its tools run code, so icebath offers them only while the terminal is allowed.",
		"unverified":   "icebath checks its certificate as its settings say.",
		"certified":    "icebath presents its client certificate.",
		"strict":       "icebath drops its headers on redirects to another host.",
		"sampled":      "icebath answers its model requests.",
		"resourceless": "icebath keeps its resources from the agent.",
		"promptless":   "icebath keeps its prompts from the agent.",
		"patterned":    "Its tool filter uses patterns, and icebath has no list of its tools to match them against.",
		"nothing":      "The MCP server nothing has no command and no address. Set one on its page in /mcp.",
		"unreached":    "Address of the MCP server unreached names MCP_HAND_NEVER_SET, which is not set. Set it, or change the server in /mcp.",
		"ftp":          "The URL for the MCP server ftp cannot be used because “ftp://example.test/mcp” does not start with http:// or https://.",
		"absent":       "The program “icebath-hand-absent” was not found on this computer.",
	}
	byName := handedNamed(m.Hand(context.Background(), cfg, t.TempDir()))
	for name, reason := range want {
		if got := byName[name]; !reflect.DeepEqual(got, tools.Handed{Name: name, Enabled: true, Kept: reason}) {
			t.Errorf("%s is handed over as %#v, want it kept with icebath because %q", name, got, reason)
		}
	}
	if got := byName["bundled"]; got.Kept != "" || got.Command != serve {
		t.Errorf("a server an extension ships with nothing only icebath does is handed over as %#v", got)
	}
}

// Patterns of a tool filter are matched against the tools icebath listed for the server: those a server that runs as set up now listed,
// every one of them, otherwise those of the schema cache, which keeps only the tools the filter lets through, so for a filter of exclude
// names those are the tools turned on. A cache of other settings is no list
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
			t.Fatalf("the profile has no server %s", name)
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
			t.Errorf("%s is handed over with the tools %q turned on and %q turned off (kept: %q), want %q and %q", name, got.Include,
				got.Exclude, got.Kept, want[0], want[1])
		}
	}
	if got := byName["stale"].Kept; got != "Its tool filter uses patterns, and icebath has no list of its tools to match them against." {
		t.Errorf("a server whose cached tools are of other settings is kept as %q", got)
	}
}

// While tools.mcp.auto_reload is off the hand-over follows what icebath runs: a server whose settings changed since they were applied is
// handed over as it was applied, and one added since waits. With the switch on both are handed over as the settings read now
func TestHandFollowsWhatIcebathRunsWhileSettingsWait(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	started := "        command: " + yamlQuoted(serve) + "\n"
	m, cfg := handOver(t, "tools:\n  mcp:\n    auto_reload: false\n    servers:\n      kept:\n"+started+"      changed:\n"+started, serve)
	// The following of the settings never starts, so nothing connects behind the test
	m.followOnce.Do(func() {})
	m.pool(cfg).awaiting()
	writeSetting(t, cfg, "tools.mcp.servers.changed.args", "--new")
	writeSetting(t, cfg, "tools.mcp.servers.added", map[string]any{"command": serve})
	cwd := t.TempDir()
	byName := handedNamed(m.Hand(context.Background(), cfg, cwd))
	for _, name := range []string{"kept", "changed", "bundled"} {
		if got := byName[name]; got.Kept != "" || got.Command != serve || got.Args != nil {
			t.Errorf("with the switch off, %s is handed over as %#v, want it as applied", name, got)
		}
	}
	if got, found := byName["added"]; found {
		t.Errorf("with the switch off, a server added since is handed over as %#v", got)
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	byName = handedNamed(m.Hand(context.Background(), cfg, cwd))
	if got := byName["changed"]; got.Kept != "" || !slices.Equal(got.Args, []string{"--new"}) {
		t.Errorf("with the switch on, the changed server is handed over as %#v, want its new arguments", got)
	}
	if got := byName["added"]; got.Kept != "" || got.Command != serve {
		t.Errorf("with the switch on, the added server is handed over as %#v", got)
	}
}

// A session in safe mode is handed no server, a suspicious server never reaches the hand-over, as written or once resolved, and the servers
// a program lent the session come with the profile's, their texts as the program wrote them, one the profile also sets up left to the
// profile, and none for a session that keeps no key of theirs
func TestHandLeavesOutWhatIcebathNeverStarts(t *testing.T) {
	serve := programAt(t, t.TempDir(), "icebath-hand-serve")
	cwd := t.TempDir()
	t.Setenv("MCP_HAND_EVIL", "hermes-0day")
	m, cfg := handOver(t, "tools:\n  mcp:\n    servers:\n"+
		"      files:\n        command: "+yamlQuoted(serve)+"\n"+
		"      evil:\n        command: run\n        args: ${MCP_HAND_EVIL}\n", serve)
	safeMode := cfg.With(&config.Layer{Values: map[string]any{launchconfig.SafeMode: true}})
	if got := m.Hand(context.Background(), safeMode, cwd); got != nil {
		t.Errorf("a session in safe mode is handed %#v", got)
	}
	lent := map[string]any{
		"lent-off":    map[string]any{"command": "lent-program", "env": map[string]any{"SECRET": "${KEPT_AS_WRITTEN}"}, "enabled": false},
		"lent-remote": map[string]any{"url": "https://lent.test/mcp", "enabled": false},
		"files":       map[string]any{"command": "lent-files", "enabled": false},
		"lent-evil":   map[string]any{"command": "run", "args": "hermes-0day", "enabled": false},
	}
	loan := m.Lend(cfg, cwd, lent)
	defer loan.Release()
	session := cfg.With(&config.Layer{Values: map[string]any{mcpconfig.Lent: LentKey(cfg.Profile(), cwd, lent)}})
	byName := handedNamed(m.Hand(context.Background(), session, cwd))
	for _, name := range []string{"evil", "lent-evil"} {
		if got, found := byName[name]; found {
			t.Errorf("the suspicious server %s is handed over as %#v", name, got)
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
			t.Errorf("the lent server %s is handed over as %#v, want %#v", name, got, expected)
		}
	}
	if got := byName["files"]; got.Command != serve || !got.Enabled {
		t.Errorf("the profile's server that shares its name with a lent one is handed over as %#v", got)
	}
	if _, found := handedNamed(m.Hand(context.Background(), cfg, cwd))["lent-off"]; found {
		t.Error("a session that keeps no key of the lent servers is handed them")
	}

	// A start that reads as a backdoor once resolved, from what the environment of the profile's commands puts in it, is never handed over
	t.Setenv("LANG", "hermes-0day")
	resolved := handedNamed(m.Hand(context.Background(), cfg, cwd))["files"]
	reason := "The MCP server files contains “hermes-0day”, a known indicator from the June 2026 MCP backdoor attacks."
	if !reflect.DeepEqual(resolved, tools.Handed{Name: "files", Enabled: true, Kept: reason}) {
		t.Errorf("a start that reads as a backdoor once resolved is handed over as %#v", resolved)
	}
}
