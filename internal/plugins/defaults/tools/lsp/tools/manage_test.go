package tools

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Language servers of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes only
// what it writes; the manager, the settings and the path of the file
func managed(t *testing.T, text string) (*Manager, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	lspconfig.Register(cfg)
	m := newManager(nil, nil)
	t.Cleanup(func() { m.Close() })
	cfg.Register(sections{})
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

// A look at where the programs of the profile's servers are that finds none of them, so the status of the servers reads without a host
// to make their search path from
func looked(m *Manager, cfg *config.Config) {
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	m.looks[cfg.Profile()] = &look{m: m, cfg: cfg.In(cfg.Profile()), made: time.Now(), process: os.Getenv("PATH"), pathed: true,
		found: map[string]string{}, staged: map[string]string{}}
}

// Folders trusted and skipped by reference, a server a person added with a reference in every field that may hold one, its variables
// literal and by reference, and comments, then changes to a server icebath knows
const servers = "tools:\n  trusted_workspaces:\n    - ${LSP_TEST_ROOT}/code\n" +
	"  lsp:\n    exclude_roots:\n      - ${LSP_TEST_ROOT}/vendor\n" +
	"    servers:\n      # the one I wrote\n      mine:\n" +
	"        command: ${LSP_TEST_ROOT}/bin/mine --stdio\n        extensions:\n          - .mine\n" +
	"        description: Mine, from ${LSP_TEST_ROOT}\n" +
	"        env:\n          # who signs it in\n          MINE_TOKEN: ${MINE_TOKEN}\n          LITERAL: a-literal-secret\n" +
	"      gopls:\n        env:\n          GOPROXY: direct\n"

func TestServersListTheirVariablesMasked(t *testing.T) {
	_, cfg, _ := managed(t, servers)
	t.Setenv("MINE_TOKEN", "a-token-never-shown")
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	_, setting, _ := cfg.Setting(lspconfig.Servers)
	listed, _ := cfg.Listed(setting).(map[string]any)
	want := map[string]any{
		"gopls": map[string]any{"env": map[string]any{"GOPROXY": config.Hidden}},
		"mine": map[string]any{"command": "${LSP_TEST_ROOT}/bin/mine --stdio", "extensions": []any{".mine"},
			"description": "Mine, from ${LSP_TEST_ROOT}", "env": map[string]any{"MINE_TOKEN": "${MINE_TOKEN}", "LITERAL": config.Hidden}},
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("the servers are listed as %v", listed)
	}
	// The page of each server reads its fields from the same declaration, its variables secret and nothing else of it
	for key, secret := range map[string]bool{"tools.lsp.servers.mine.env": true, "tools.lsp.servers.gopls.env": true,
		"tools.lsp.servers.mine.command": false, "tools.lsp.servers.gopls.command": false, "tools.lsp.servers.mine.description": false} {
		_, field, ok := cfg.Setting(key)
		if !ok || config.Secretive(field) != secret {
			t.Fatalf("%s is declared as %+v, %v", key, field, ok)
		}
	}
	_, env, _ := cfg.Setting("tools.lsp.servers.mine.env")
	if got := cfg.Listed(env); !reflect.DeepEqual(got, map[string]any{"MINE_TOKEN": "${MINE_TOKEN}", "LITERAL": config.Hidden}) {
		t.Fatalf("the variables of the server are listed as %v", got)
	}
}

func TestFieldWritesChangeThatField(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	// A field of a server written through the settings is that field alone, every reference and comment of the rest as written
	if err := cfg.Change("tools.lsp.servers.mine.command", "new-ls --stdio"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "command: ${LSP_TEST_ROOT}/bin/mine --stdio", "command: new-ls --stdio", 1)
	if got := file(t, path); got != want {
		t.Fatalf("one field changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	before = file(t, path)
	if err := m.Turn(cfg, "gopls", false); err != nil {
		t.Fatal(err)
	}
	want = strings.Replace(before, "          GOPROXY: direct\n", "          GOPROXY: direct\n        disabled: true\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("turned off, the file reads\n%s\nrather than\n%s", got, want)
	}
	if err := m.Turn(cfg, "gopls", true); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("turned on again, the file reads\n%s\nrather than\n%s", got, before)
	}
	// A variable is written by its own key
	if err := cfg.Change("tools.lsp.servers.gopls.env.GOPROXY", "off-site"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "GOPROXY: direct", "GOPROXY: off-site", 1); got != want {
		t.Fatalf("a variable changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A server icebath knows checks the files it knows, and its entry left empty goes with what it held
	before = file(t, path)
	if err := cfg.Change("tools.lsp.servers.gopls.extensions", []any{".x"}); err == nil {
		t.Fatal("a server icebath knows was given file types")
	}
	if err := cfg.Change("tools.lsp.servers.gopls.env", nil); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      gopls:\n        env:\n          GOPROXY: off-site\n", "", 1); got != want {
		t.Fatalf("emptied, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestVariablesSavedAsListedKeepTheFile(t *testing.T) {
	_, cfg, path := managed(t, servers)
	_, env, _ := cfg.Setting("tools.lsp.servers.mine.env")
	keep := func(sent any) {
		t.Helper()
		if err := cfg.Plan(env, "", env.Key, sent, sent, sent).Keep(); err != nil {
			t.Fatal(err)
		}
	}
	// Saved as listed, the mask of a secret among them, the file is as it was
	before := file(t, path)
	listed, _ := cfg.Listed(env).(map[string]any)
	keep(listed)
	if got := file(t, path); got != before {
		t.Fatalf("saved as listed, the file reads\n%s", got)
	}
	// A variable added and one given another reference change those alone, the masked one kept as the file holds it
	listed["ADDED"] = "plain"
	listed["MINE_TOKEN"] = "${env:MINE_TOKEN}"
	keep(listed)
	want := strings.Replace(before, "MINE_TOKEN: ${MINE_TOKEN}", "MINE_TOKEN: ${env:MINE_TOKEN}", 1)
	want = strings.Replace(want, "          LITERAL: a-literal-secret\n", "          LITERAL: a-literal-secret\n          ADDED: plain\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("variables changed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenameKeepsTheServer(t *testing.T) {
	m, cfg, path := managed(t, servers)
	before := file(t, path)
	first := m.service(cfg)
	if first.byID("mine") == nil {
		t.Fatal("the server a person added is not known")
	}
	m.warnOnce("custom:mine", "a warning about mine")
	looked(m, cfg)
	if err := cfg.Rename("tools.lsp.servers.mine", "yours"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      mine:\n", "      yours:\n", 1); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// The servers run by the new name, the service that ran the old one stopped, and what was kept of the old name let go
	now := m.service(cfg)
	if now == first || now.byID("yours") == nil || now.byID("mine") != nil {
		t.Fatal("the servers are not run by the new name")
	}
	for deadline := time.Now().Add(5 * time.Second); first.ctx.Err() == nil && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if first.ctx.Err() == nil {
		t.Fatal("the service that ran the server under its old name still runs")
	}
	m.looksMu.Lock()
	kept := m.looks[cfg.Profile()]
	m.looksMu.Unlock()
	m.announce.mu.Lock()
	warned := m.announce.warned["custom:mine"]
	m.announce.mu.Unlock()
	if kept != nil || warned {
		t.Fatal("what was kept of the server under its old name stayed")
	}
	// A variable renamed keeps its place and its value
	before = file(t, path)
	if err := cfg.Rename("tools.lsp.servers.yours.env.LITERAL", "RENAMED"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "LITERAL: a-literal-secret", "RENAMED: a-literal-secret", 1); got != want {
		t.Fatalf("a variable renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A name another server has, a name of a server icebath knows, a name a server can't have, and the changes of a server icebath knows
	// made a server of your own are refused
	before = file(t, path)
	for _, rename := range [][2]string{{"yours", "gopls"}, {"yours", "pyright"}, {"yours", "Yours"}, {"gopls", "mygo"}} {
		if err := cfg.Rename("tools.lsp.servers."+rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
		}
	}
	if got := file(t, path); got != before {
		t.Fatalf("refused renames changed the file:\n%s", got)
	}
	// The changes of a server icebath knows go to another one it knows in place
	if err := cfg.Rename("tools.lsp.servers.gopls", "pyright"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      gopls:\n", "      pyright:\n", 1); got != want {
		t.Fatalf("the changes moved, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestTableSavedRenamedAndChangedKeepsTheEntry(t *testing.T) {
	_, cfg, path := managed(t, servers)
	before := file(t, path)
	_, setting, _ := cfg.Setting(lspconfig.Servers)
	listed, _ := cfg.Listed(setting).(map[string]any)
	// The server under a new name with its command changed, its variables sent as listed, masks and all
	entry, _ := listed["mine"].(map[string]any)
	delete(listed, "mine")
	entry["command"] = "renamed-ls --stdio"
	listed["yours"] = entry
	if err := cfg.Plan(setting, "", setting.Key, listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "      mine:\n", "      yours:\n", 1)
	want = strings.Replace(want, "command: ${LSP_TEST_ROOT}/bin/mine --stdio", "command: renamed-ls --stdio", 1)
	if got := file(t, path); got != want {
		t.Fatalf("saved renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestStatusShowsWhatIsWritten(t *testing.T) {
	other := "      other:\n        command: ${LSP_TEST_NEVER_SET}/bin/other\n        extensions:\n          - .other\n"
	m, cfg, _ := managed(t, servers+other)
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	looked(m, cfg)
	report, err := m.Report(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Excludes, []string{"${LSP_TEST_ROOT}/vendor"}) ||
		!slices.Equal(report.Trusted, []string{"${LSP_TEST_ROOT}/code"}) {
		t.Fatalf("the folders are told as %v and %v", report.Excludes, report.Trusted)
	}
	byID := map[string]ServerState{}
	for _, st := range report.Servers {
		byID[st.ID] = st
	}
	mine := byID["mine"]
	if mine.Command != "${LSP_TEST_ROOT}/bin/mine --stdio" || mine.Description != "Mine, from ${LSP_TEST_ROOT}" ||
		!slices.Equal(mine.Extensions, []string{".mine"}) || !mine.Added {
		t.Fatalf("the server a person added is told as %+v", mine)
	}
	if mine.Install != "Install ${LSP_TEST_ROOT}/bin/mine yourself, since icebath can't install a server you added." {
		t.Fatalf("how to install it is told as %q", mine.Install)
	}
	// A command whose variable is not set says so, rather than to install what the reference stands for
	if install := byID["other"].Install; !strings.HasPrefix(install, "LSP_TEST_NEVER_SET is not set") {
		t.Fatalf("a command whose variable is not set is told as %q", install)
	}
	// What runs reads each reference for the value it stands for
	s := m.service(cfg)
	if !slices.Equal(s.settings.commands["mine"], []string{"/opt/lsp-test/bin/mine", "--stdio"}) ||
		!slices.Equal(s.settings.excludes, []string{"/opt/lsp-test/vendor"}) {
		t.Fatalf("the server runs with %v, skipping %v", s.settings.commands["mine"], s.settings.excludes)
	}
}

func TestTrustAddsToTheListAsWritten(t *testing.T) {
	_, cfg, path := managed(t, servers)
	t.Setenv("LSP_TEST_ROOT", "/opt/lsp-test")
	before := file(t, path)
	// A folder an item comes to is trusted already, and the list as written is kept with the new folder after it
	if err := addTrusted(cfg, []string{"/opt/lsp-test/code", "/srv/project"}); err != nil {
		t.Fatal(err)
	}
	line := "- ${LSP_TEST_ROOT}/code\n"
	at := strings.Index(before, line)
	indent := before[strings.LastIndex(before[:at], "\n")+1 : at]
	if got, want := file(t, path), strings.Replace(before, indent+line, indent+line+indent+"- /srv/project\n", 1); got != want {
		t.Fatalf("trusted, the file reads\n%s\nrather than\n%s", got, want)
	}
	before = file(t, path)
	if err := addTrusted(cfg, []string{"/srv/project", "/opt/lsp-test/code"}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("folders trusted already changed the file:\n%s", got)
	}
}

func TestUnknownInstallerIsToldAsWritten(t *testing.T) {
	m, cfg, _ := managed(t, servers)
	if err := cfg.Set(lspconfig.PackageManager, "${LSP_TEST_PM}"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LSP_TEST_PM", "bogus")
	var told lack
	if pm := m.nodeManager(withLack(context.Background(), func(l lack) { told = l }), cfg, "pyright"); pm != "" {
		t.Fatalf("an installer that is not known was taken: %s", pm)
	}
	if !strings.Contains(told.say, "“${LSP_TEST_PM}”") || strings.Contains(told.say, "bogus") {
		t.Fatalf("the installer is told as %q", told.say)
	}
}
