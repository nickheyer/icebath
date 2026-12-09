package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Catalog of one server an extension ships
type shipping struct{}

func (shipping) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "shipped", Extension: "kit", Launch: mcp.Launch{Type: "stdio", Command: "ship",
		Env: map[string]string{"A": "b"}}}}
}

// Manager of the servers of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes
// only what it writes. The manager, the settings and the path of the file. The manager closes as the test ends, so the following of the
// settings its pools started ends before the folder goes
func managed(t *testing.T, text string) (*Manager, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	catalog := &mcp.Registry{}
	catalog.Register(shipping{})
	m := newManager(cfg, catalog, Helpers{}, nil)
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

// A server with a reference in every way it may hold one, its credentials literal and by reference, and comments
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
		t.Fatalf("the servers are listed as %v", listed)
	}
	// The page of each server reads its fields from the same declaration, secret where the table says so
	for key, secret := range map[string]bool{"tools.mcp.servers.one.env": true, "tools.mcp.servers.two.headers": true,
		"tools.mcp.servers.two.oauth.client_secret": true, "tools.mcp.servers.two.client_key_passphrase": true,
		"tools.mcp.servers.two.url": false} {
		_, field, ok := cfg.Setting(key)
		if !ok || config.Secretive(field) != secret {
			t.Fatalf("%s is declared as %+v, %v", key, field, ok)
		}
	}
	// A server run on this computer has no address of its own, and one reached at an address no command
	if _, _, ok := cfg.Setting("tools.mcp.servers.one.url"); ok {
		t.Fatal("a server run by a command declares an address")
	}
	if _, _, ok := cfg.Setting("tools.mcp.servers.two.command"); ok {
		t.Fatal("a server reached at an address declares a command")
	}
	if fields := mcpconfig.Only(true); !reflect.DeepEqual(fields[:3], []string{mcpconfig.URL, mcpconfig.Headers, "transport"}) {
		t.Fatalf("what only a server reached at an address holds is %v", fields)
	}
}

func TestFieldWritesChangeThatField(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	// A field of a server written through the settings is that field alone, every reference and comment of the rest as written
	if err := cfg.Change("tools.mcp.servers.one.trust", "untrusted"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "trust: full", "trust: untrusted", 1); got != want {
		t.Fatalf("one field changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	before = file(t, path)
	if err := m.Enable(cfg, "one", false); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "enabled: true", "enabled: false", 1); got != want {
		t.Fatalf("turned off, the file reads\n%s\nrather than\n%s", got, want)
	}
	before = file(t, path)
	if err := m.SetFilter(cfg, "one", mcpconfig.Include, []string{"write"}); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "            - read", "            - write", 1); got != want {
		t.Fatalf("filtered, the file reads\n%s\nrather than\n%s", got, want)
	}
	// The filter dropped takes its group with it, and nothing else
	if err := m.SetFilter(cfg, "one", mcpconfig.Include, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "        tools:\n          include:\n            - read\n", "", 1); got != want {
		t.Fatalf("unfiltered, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Words of a command given as a list are kept as one line a shell splits
	if err := cfg.Change("tools.mcp.servers.one.args", []any{"--flag", "two words"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("tools.mcp.servers.one.args"); got != "--flag 'two words'" {
		t.Fatalf("the words are kept as %v", got)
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
	// A header added, a header spelled again where names ignore case, and the masks of the rest, change those alone
	before := file(t, path)
	listed, _ := cfg.Listed(headers).(map[string]any)
	if listed["Authorization"] != config.Hidden {
		t.Fatalf("the headers are listed as %v", listed)
	}
	listed["authorization"] = listed["Authorization"]
	delete(listed, "Authorization")
	listed["Accept"] = "text/plain"
	keep(headers, listed)
	want := strings.Replace(before, "          Authorization:", "          authorization:", 1)
	want = strings.Replace(want, "          X-Key: a-literal-key\n", "          X-Key: a-literal-key\n          Accept: text/plain\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("headers changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A variable taken out, and one given a new value typed as a reference, change those alone
	before = file(t, path)
	vars, _ := cfg.Listed(env).(map[string]any)
	delete(vars, "LITERAL")
	vars["GITHUB_TOKEN"] = "${env:GITHUB_TOKEN}"
	keep(env, vars)
	want = strings.Replace(strings.Replace(before, "          LITERAL: a-literal-secret\n", "", 1), "GITHUB_TOKEN: ${GITHUB_TOKEN}",
		"GITHUB_TOKEN: ${env:GITHUB_TOKEN}", 1)
	if got := file(t, path); got != want {
		t.Fatalf("variables changed, the file reads\n%s\nrather than\n%s", got, want)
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
	// Saved as listed, masks and all, the file is as it was
	save("two", listed("two"))
	if got := file(t, path); got != before {
		t.Fatalf("saved as listed, the file reads\n%s", got)
	}
	// One part changed changes that part alone
	settings := listed("two")
	settings["url"] = "https://example.test/other"
	save("two", settings)
	if got, want := file(t, path), strings.Replace(before, "url: https://example.test/${MCP_PATH}", "url: https://example.test/other",
		1); got != want {
		t.Fatalf("saved with its address changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// Words of a command sent back as they are listed stay as written, and a server new to the file is written whole
	before = file(t, path)
	save("one", listed("one"))
	save("three", map[string]any{"command": "new", "args": []any{"a", "b c"}, "env": []any{"X=${X_TOKEN}"}})
	if got := file(t, path); !inOrder(before, got) || !strings.Contains(got, "      three:\n") {
		t.Fatalf("a new server changed the others:\n%s", got)
	}
	if got := cfg.Stored("tools.mcp.servers.three"); !reflect.DeepEqual(got, map[string]any{"command": "new", "args": "a 'b c'",
		"env": map[string]any{"X": "${X_TOKEN}"}}) {
		t.Fatalf("the new server is kept as %v", got)
	}
	// A server whose settings read as a backdoor once a reference is put in is refused, as written it looks harmless
	t.Setenv("MCP_TEST_EVIL", "hermes-0day")
	issues, err := m.Save(cfg, "four", map[string]any{"command": "run", "args": "${MCP_TEST_EVIL}"})
	if err == nil && len(issues) == 0 {
		t.Fatal("a server that reads as a backdoor was saved")
	}
	if err := cfg.Change("tools.mcp.servers.one.args", "${MCP_TEST_EVIL}"); err == nil {
		t.Fatal("a field that makes the server read as a backdoor was written")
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
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	if !m.pool(cfg).store("three").HasTokens() || m.pool(cfg).store("one").HasTokens() {
		t.Fatal("the sign-in did not move with the server")
	}
	// A name another server has, a name a server can't have and a server an extension ships are refused
	for _, rename := range [][2]string{{"three", "two"}, {"three", "Three"}, {"shipped", "mine"}} {
		if err := cfg.Rename("tools.mcp.servers."+rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
		}
	}
}

func TestShippedServersAreKeptWholeOnceChanged(t *testing.T) {
	m, cfg, _ := managed(t, servers)
	if m.Stored(cfg, "shipped") != nil {
		t.Fatal("a server an extension ships is in the file before it is changed")
	}
	if err := m.Enable(cfg, "shipped", false); err != nil {
		t.Fatal(err)
	}
	if got := m.Stored(cfg, "shipped"); !reflect.DeepEqual(got, map[string]any{"command": "ship", "env": map[string]any{"A": "b"},
		"enabled": false}) {
		t.Fatalf("changed, the server the extension ships is kept as %v", got)
	}
}

// Whether every line of the text before is a line of the text after, in the same order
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
