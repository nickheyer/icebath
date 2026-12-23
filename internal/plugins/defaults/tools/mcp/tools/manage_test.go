package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// shipping provides a bundled stdio server entry for config management tests.
type shipping struct{}

func (shipping) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "shipped", Extension: "kit", Launch: mcp.Launch{Type: "stdio", Command: "ship",
		Env: map[string]string{"A": "b"}}}}
}

// managed initializes a test Servers, config store, and config file path, closing the Servers on cleanup.
func managed(t *testing.T, text string) (*Servers, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	catalog := &mcp.Registry{}
	catalog.Register(shipping{})
	m := newServers(cfg, catalog, Helpers{}, nil)
	t.Cleanup(func() { m.Close() })
	cfg.Register(sections{m: m})
	guard(cfg, m)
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
	return m, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// servers is a sample config fixture with references, literal and referenced secrets, and YAML comments.
const servers = "tools:\n  mcp:\n    servers:\n      # the first\n      one:\n        command: run\n" +
	"        args: --token ${GITHUB_TOKEN}\n" +
	"        env:\n          GITHUB_TOKEN: ${GITHUB_TOKEN}\n          LITERAL: a-literal-secret\n" +
	"        trust: full\n        enabled: true\n" +
	"        tools:\n          include:\n            - read\n      # the second\n      two:\n        url: https://example.test/${MCP_PATH}\n" +
	"        headers:\n          # who calls\n          Authorization: Bearer ${MCP_TOKEN}\n          X-Key: a-literal-key\n" +
	"        oauth:\n          client_id: me\n          client_secret: a-client-secret\n        client_key_passphrase: a-passphrase\n"

func TestServersDeclareTheirSecrets(t *testing.T) {
	_, cfg, _ := managed(t, servers)
	t.Setenv("GITHUB_TOKEN", "a-token-never-shown")
	_, setting, _ := cfg.Setting(mcpconfig.Servers)
	listed, _ := cfg.Listed(setting).(map[string]any)
	want := map[string]any{
		"one": map[string]any{"command": "run", "args": "--token ${GITHUB_TOKEN}", "env": map[string]any{"GITHUB_TOKEN": "${GITHUB_TOKEN}",
			"LITERAL": config.Hidden}, "trust": "full", "enabled": true, "tools": map[string]any{"include": []any{"read"}}},
		"two": map[string]any{"url": "https://example.test/${MCP_PATH}", "headers": map[string]any{"Authorization": config.Hidden,
			"X-Key": config.Hidden}, "oauth": map[string]any{"client_id": "me", "client_secret": config.Hidden},
			"client_key_passphrase": config.Hidden},
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed servers = %v", listed)
	}
	// Verify field secret declarations match the schema.
	for key, secret := range map[string]bool{"tools.mcp.servers.one.env": true, "tools.mcp.servers.two.headers": true,
		"tools.mcp.servers.two.oauth.client_secret": true, "tools.mcp.servers.two.client_key_passphrase": true,
		"tools.mcp.servers.two.url": false} {
		_, field, ok := cfg.Setting(key)
		if !ok || config.Secretive(field) != secret {
			t.Fatalf("%s field = %+v, ok=%v", key, field, ok)
		}
	}
	// Stdio servers omit url, and remote servers omit command.
	if _, _, ok := cfg.Setting("tools.mcp.servers.one.url"); ok {
		t.Fatal("stdio server declared url")
	}
	if _, _, ok := cfg.Setting("tools.mcp.servers.two.command"); ok {
		t.Fatal("remote server declared command")
	}
	if fields := mcpconfig.Only(true); !reflect.DeepEqual(fields[:3], []string{mcpconfig.URL, mcpconfig.Headers, "transport"}) {
		t.Fatalf("remote-only fields = %v", fields)
	}
}

func TestFieldWritesChangeThatField(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	// Single-field writes modify only that field while preserving surrounding comments and references.
	if err := cfg.Change("tools.mcp.servers.one.trust", "untrusted"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "trust: full", "trust: untrusted", 1); got != want {
		t.Fatalf("after trust change:\n%s\nwant:\n%s", got, want)
	}
	before = file(t, path)
	if err := m.Enable(cfg, "one", false); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "enabled: true", "enabled: false", 1); got != want {
		t.Fatalf("after disable:\n%s\nwant:\n%s", got, want)
	}
	before = file(t, path)
	if err := m.SetFilter(cfg, "one", mcpconfig.Include, []string{"write"}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "            - read", "            - write", 1); got != want {
		t.Fatalf("after filter update:\n%s\nwant:\n%s", got, want)
	}
	// Clearing the filter also removes its empty tools parent block.
	if err := m.SetFilter(cfg, "one", mcpconfig.Include, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "        tools:\n          include:\n            - read\n", "", 1); got != want {
		t.Fatalf("after filter removal:\n%s\nwant:\n%s", got, want)
	}
	// Slice args are normalized into a shell-quoted string.
	if err := cfg.Change("tools.mcp.servers.one.args", []any{"--flag", "two words"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("tools.mcp.servers.one.args"); got != "--flag 'two words'" {
		t.Fatalf("stored args = %v", got)
	}
}

func TestHeadersAndVariables(t *testing.T) {
	_, cfg, path := managed(t, servers)
	_, headers, _ := cfg.Setting("tools.mcp.servers.two.headers")
	_, env, _ := cfg.Setting("tools.mcp.servers.one.env")
	keep := func(setting config.Setting, sent any) {
		t.Helper()
		if err := cfg.Plan(setting, "", setting.Key, sent, sent, sent).Keep(); err != nil {
			t.Fatal(err)
		}
	}
	// Adding a header or changing its casing updates only those entries while preserving masked values.
	before := file(t, path)
	listed, _ := cfg.Listed(headers).(map[string]any)
	if listed["Authorization"] != config.Hidden {
		t.Fatalf("listed headers = %v", listed)
	}
	listed["authorization"] = listed["Authorization"]
	delete(listed, "Authorization")
	listed["Accept"] = "text/plain"
	keep(headers, listed)
	want := strings.Replace(before, "          Authorization:", "          authorization:", 1)
	want = strings.Replace(want, "          X-Key: a-literal-key\n", "          X-Key: a-literal-key\n          Accept: text/plain\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after header changes:\n%s\nwant:\n%s", got, want)
	}
	// Removing one env var and updating another preserves untouched entries.
	before = file(t, path)
	vars, _ := cfg.Listed(env).(map[string]any)
	delete(vars, "LITERAL")
	vars["GITHUB_TOKEN"] = "${env:GITHUB_TOKEN}"
	keep(env, vars)
	want = strings.Replace(strings.Replace(before, "          LITERAL: a-literal-secret\n", "", 1), "GITHUB_TOKEN: ${GITHUB_TOKEN}",
		"GITHUB_TOKEN: ${env:GITHUB_TOKEN}", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after env changes:\n%s\nwant:\n%s", got, want)
	}
}

func TestSaveWholeKeepsWhatIsWritten(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	_, setting, _ := cfg.Setting(mcpconfig.Servers)
	listed := func(name string) map[string]any {
		whole, _ := cfg.Listed(setting).(map[string]any)
		entry, _ := whole[name].(map[string]any)
		return entry
	}
	save := func(name string, settings map[string]any) {
		t.Helper()
		issues, err := m.Save(cfg, name, settings)
		if err != nil || len(issues) > 0 {
			t.Fatalf("saving %s: %v %v", name, issues, err)
		}
	}
	// Saving the listed map unchanged leaves the file intact.
	save("two", listed("two"))
	if got := file(t, path); got != before {
		t.Fatalf("unchanged save modified file:\n%s", got)
	}
	// Updating one field changes only that field.
	settings := listed("two")
	settings["url"] = "https://example.test/other"
	save("two", settings)
	if got, want := file(t, path), strings.Replace(before, "url: https://example.test/${MCP_PATH}", "url: https://example.test/other",
		1); got != want {
		t.Fatalf("after url update:\n%s\nwant:\n%s", got, want)
	}
	// Saving listed args preserves their existing formatting, while new servers are written completely.
	before = file(t, path)
	save("one", listed("one"))
	save("three", map[string]any{"command": "new", "args": []any{"a", "b c"}, "env": []any{"X=${X_TOKEN}"}})
	if got := file(t, path); !inOrder(before, got) || !strings.Contains(got, "      three:\n") {
		t.Fatalf("new server altered existing entries:\n%s", got)
	}
	if got := cfg.Stored("tools.mcp.servers.three"); !reflect.DeepEqual(got, map[string]any{"command": "new", "args": "a 'b c'",
		"env": map[string]any{"X": "${X_TOKEN}"}}) {
		t.Fatalf("stored server three = %v", got)
	}
	// Servers with expanded variables matching backdoor indicators are rejected.
	t.Setenv("MCP_TEST_EVIL", campaignTag)
	issues, err := m.Save(cfg, "four", map[string]any{"command": "run", "args": "${MCP_TEST_EVIL}"})
	if err == nil && len(issues) == 0 {
		t.Fatal("expected backdoor server to be rejected")
	}
	if err := cfg.Change("tools.mcp.servers.one.args", "${MCP_TEST_EVIL}"); err == nil {
		t.Fatal("expected backdoor field write to be rejected")
	}
}

func TestRenameKeepsTheServer(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	store := m.pool(cfg).store("one")
	if err := store.SetTokens(&mcp.Token{AccessToken: "an-access-token"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Rename("tools.mcp.servers.one", "three"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      one:", "      three:", 1); got != want {
		t.Fatalf("after rename:\n%s\nwant:\n%s", got, want)
	}
	if !m.pool(cfg).store("three").HasTokens() || m.pool(cfg).store("one").HasTokens() {
		t.Fatal("OAuth tokens did not move with the renamed server")
	}
	// Reject collisions, invalid names, and bundled extension servers.
	for _, rename := range [][2]string{{"three", "two"}, {"three", "Three"}, {"shipped", "mine"}} {
		if err := cfg.Rename("tools.mcp.servers."+rename[0], rename[1]); err == nil {
			t.Fatalf("unexpectedly renamed %s to %s", rename[0], rename[1])
		}
	}
}

func TestShippedServersAreKeptWholeOnceChanged(t *testing.T) {
	m, cfg, _ := managed(t, servers)
	if m.Stored(cfg, "shipped") != nil {
		t.Fatal("bundled server present in stored config before modification")
	}
	if err := m.Enable(cfg, "shipped", false); err != nil {
		t.Fatal(err)
	}
	// The change is kept over the package's settings, so the server stays the extension's and is still whole.
	if m.Stored(cfg, "shipped") != nil {
		t.Fatal("changing a bundled server copied it into the profile's own servers")
	}
	if got := m.base(cfg, "shipped"); got["command"] != "ship" || got["enabled"] != false || len(envOf(got["env"])) != 1 ||
		envOf(got["env"])["A"] != "b" {
		t.Fatalf("modified bundled server = %v", got)
	}
}

// inOrder reports whether every line in before appears in after in the same order.
func inOrder(before, after string) bool {
	lines := strings.Split(after, "\n")
	at := 0
	for line := range strings.SplitSeq(before, "\n") {
		for at < len(lines) && lines[at] != line {
			at++
		}
		if at == len(lines) {
			return false
		}
		at++
	}
	return true
}
