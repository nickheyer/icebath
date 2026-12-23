package tools

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// logged captures zerolog output for the duration of a test as newline-delimited JSON.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// record returns the parsed JSON fields for the first log entry starting with message, failing the test if missing.
func record(t *testing.T, out *bytes.Buffer, message string) map[string]any {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) != nil {
			continue
		}
		if text, _ := fields[zerolog.MessageFieldName].(string); strings.HasPrefix(text, message) {
			return fields
		}
	}
	t.Fatalf("nothing logged starts with %q in %q", message, out.String())
	return nil
}

// TestFailedConnectLogsServerTextSafely verifies that failed connection logs redact credentials, strip TAG characters, restore variable references, and include recent stderr lines.
func TestFailedConnectLogsServerTextSafely(t *testing.T) {
	m, cfg, _ := managed(t, "")
	p := m.pool(cfg)
	path := logPath(p.dir())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stderr := "12:00:00 starting MCP server 'srv'\n12:00:00 an earlier start\n" +
		"12:00:01 starting MCP server 'other'\n" +
		"12:00:02 starting MCP server 'srv'\n" +
		"12:00:03 refused token=secretvalue" + hiddenOrder + "\n" +
		"12:00:04 listening as alpha-rendered-value-1234\n"
	if err := os.WriteFile(path, []byte(stderr), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &spec{Name: "srv", Command: "/opt/alpha-rendered-value-1234/run", resolved: map[string]string{"${SRV_HOME}": "alpha-rendered-value-1234"}}
	out := logged(t)
	p.logFailure(s, "The server closed the connection.")
	fields := record(t, out, "MCP server failed to connect")
	want := "MCP server failed to connect\n  child stderr tail (full log: mcp-stderr.log):\n    starting MCP server 'srv'\n" +
		"    12:00:03 refused [REDACTED]\n    12:00:04 listening as ${SRV_HOME}"
	if got := fields[zerolog.MessageFieldName]; got != want {
		t.Errorf("failed connect log = %q, want %q", got, want)
	}
	if fields["error"] != "The server closed the connection." || fields["command"] != "/opt/${SRV_HOME}/run" || fields["server"] != "srv" {
		t.Errorf("logged fields = %v", fields)
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || strings.Contains(line, "alpha-rendered") || tagged(line) {
		t.Errorf("log leaked credential, rendered value, or TAG character: %q", line)
	}
	if note := stderrNote(&spec{Name: "absent"}, path); note != "" {
		t.Errorf("unexpected note for silent server: %q", note)
	}
	if note := stderrNote(s, filepath.Join(t.TempDir(), "missing.log")); note != "" {
		t.Errorf("unexpected note for missing log: %q", note)
	}
}

// TestUnsetValueFailsWithoutConnecting verifies that servers with unset variables fail early without remaining in connecting state.
func TestUnsetValueFailsWithoutConnecting(t *testing.T) {
	t.Setenv("MCP_MANAGER_UNSET", "")
	m, cfg, _ := managed(t, "tools:\n  mcp:\n    servers:\n      unset:\n        command: run\n        args: --token ${MCP_MANAGER_UNSET}\n")
	p := m.pool(cfg)
	p.connectAll(t.Context(), map[string]*spec{"unset": p.specs()["unset"]})
	p.mu.Lock()
	connecting := p.connecting["unset"]
	p.mu.Unlock()
	if connecting {
		t.Fatal("server with unset variable still marked connecting")
	}
	if got := namesOf(p.awaiting()); !slices.Contains(got, "unset") {
		t.Errorf("awaiting = %v, want unset", got)
	}
	var found bool
	for _, status := range m.Status(cfg) {
		if status.Name != "unset" {
			continue
		}
		found = true
		if status.State != "failed" || !strings.Contains(status.Error, "MCP_MANAGER_UNSET") {
			t.Errorf("server status = %q (%q)", status.State, status.Error)
		}
	}
	if !found {
		t.Error("unset server missing from Status")
	}
}

// TestStoppedConnectKeepsNoFailure verifies that stopping or replacing a server mid-connect records no failure, strike, or cooldown.
func TestStoppedConnectKeepsNoFailure(t *testing.T) {
	asked, release := make(chan struct{}, 1), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case asked <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(origin.Close)
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	// Unblock open HTTP handlers before closing httptest.Server.
	t.Cleanup(free)
	m, cfg, _ := managed(t, "")
	p := m.pool(cfg)
	s := parseSpec(p.cfg, "slow", map[string]any{"url": origin.URL + "/mcp"}, "")
	ended := make(chan error, 1)
	go func() {
		_, err := p.connect(t.Context(), s)
		ended <- err
	}()
	<-asked
	// Simulate dropping the server while connection is in progress.
	p.mu.Lock()
	srv := p.servers["slow"]
	delete(p.servers, "slow")
	p.mu.Unlock()
	srv.mu.Lock()
	close(srv.stop)
	srv.mu.Unlock()
	free()
	if err := <-ended; err == nil {
		t.Fatal("expected connect error for stopped server")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, cooling := p.cooldown["slow"]
	if p.failures["slow"] != "" || cooling || p.strikes["slow"] != 0 || p.connecting["slow"] || p.servers["slow"] != nil {
		t.Errorf("stopped server retained failure=%q cooldown=%v strikes=%d connecting=%v", p.failures["slow"], cooling,
			p.strikes["slow"], p.connecting["slow"])
	}
}

// TestStoppedProfileStartsNoServer verifies that connect aborts cleanly when the profile has already been stopped.
func TestStoppedProfileStartsNoServer(t *testing.T) {
	m, cfg, _ := managed(t, "")
	p := m.pool(cfg)
	if err := m.Stop(cfg.Profile()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.connecting["late"] = true
	p.mu.Unlock()
	s := parseSpec(p.cfg, "late", map[string]any{"command": "run"}, "")
	if _, err := p.connect(t.Context(), s); err == nil || err.Error() != "The server was not started because its profile stopped." {
		t.Fatalf("connect error = %v", err)
	}
	p.mu.Lock()
	kept, connecting := p.servers["late"], p.connecting["late"]
	p.mu.Unlock()
	if kept != nil || connecting {
		t.Errorf("stopped profile kept server=%v connecting=%v", kept, connecting)
	}
	if m.pool(cfg) == p {
		t.Error("stopped profile reused stale pool")
	}
}

// TestFailedConnectWithoutACommandLogsNone verifies that remote servers omit the command field on failure logs.
func TestFailedConnectWithoutACommandLogsNone(t *testing.T) {
	m, cfg, _ := managed(t, "")
	out := logged(t)
	m.pool(cfg).logFailure(&spec{Name: "remote", URL: "https://srv.test/mcp"}, "The server refused the connection.")
	fields := record(t, out, "MCP server failed to connect")
	if _, ok := fields["command"]; ok || fields[zerolog.MessageFieldName] != "MCP server failed to connect" {
		t.Errorf("remote failure fields = %v", fields)
	}
}

// TestDroppedToolsLogSafely verifies that dropPhantoms redacts credentials and strips TAG characters from dropped tool names.
func TestDroppedToolsLogSafely(t *testing.T) {
	lazy := &server{name: "srv", cached: []*mcp.Tool{{Name: "kept"}, {Name: "fetch" + hiddenOrder + " token=secretvalue"}}}
	live := &server{name: "srv", state: stateRecycled, tools: []*mcp.Tool{{Name: "kept"}}}
	out := logged(t)
	(&pool{}).dropPhantoms(lazy, live)
	fields := record(t, out, "MCP server no longer offers cached tools")
	if fields["tools"] != "fetch [REDACTED]" {
		t.Errorf("logged dropped tools = %q", fields["tools"])
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("dropped tools log leaked credential or TAG character: %q", line)
	}
}

// TestDescribeSuggestsNodeForItsPrograms verifies that a missing npx gets the Node.js install hint and another missing program does not.
func TestDescribeSuggestsNodeForItsPrograms(t *testing.T) {
	if got := describe(&exec.Error{Name: "npx", Err: exec.ErrNotFound}); !strings.Contains(got, "Install Node.js") {
		t.Errorf("describe(missing npx) = %q, want the Node.js hint", got)
	}
	if got := describe(&exec.Error{Name: "uvx", Err: exec.ErrNotFound}); strings.Contains(got, "Install Node.js") {
		t.Errorf("describe(missing uvx) = %q, want no Node.js hint", got)
	}
}

// TestNodeLoadErrorsNameTheAddOn verifies the add-on path and module versions read from a Node.js native module load error.
func TestNodeLoadErrorsNameTheAddOn(t *testing.T) {
	stderr := "Error: The module '/srv/node_modules/db/build/Release/db.node'\nwas compiled against a different Node.js version using\n" +
		"NODE_MODULE_VERSION 108. This version of Node.js requires\nNODE_MODULE_VERSION 115. Please try re-compiling."
	if m := abiModule().FindStringSubmatch(stderr); m == nil || m[1] != "/srv/node_modules/db/build/Release/db.node" {
		t.Errorf("abiModule matched %q", m)
	}
	if v := abiVersions().FindStringSubmatch(stderr); v == nil || v[1] != "108" || v[2] != "115" {
		t.Errorf("abiVersions matched %q", v)
	}
}

// TestLauncherTables verifies Windows launcher suffixes, the managed launchers, and the Windows variables stdio servers inherit.
func TestLauncherTables(t *testing.T) {
	if got := windowsLauncher().ReplaceAllString(`C:\nodejs\NPX.CMD`, ""); got != `C:\nodejs\NPX` {
		t.Errorf("windowsLauncher left %q", got)
	}
	if launchers := managedLaunchers(); launchers["npx"] != packages.NPM || launchers["uvx"] != packages.UV || launchers["python"] != "" {
		t.Errorf("managedLaunchers() = %v", launchers)
	}
	if env := safeWindowsEnv(); !env["APPDATA"] || !env["USERPROFILE"] || env["PATH"] {
		t.Errorf("safeWindowsEnv() = %v", env)
	}
}

// TestSettingWordsAndReferences verifies stamped log lines, setting words read as booleans, commit hashes told apart from branch
// names, and ${NAME} references.
func TestSettingWordsAndReferences(t *testing.T) {
	if !stamped().MatchString("2026-07-05 14:30:00,123 started") || !stamped().MatchString(stamp()) || stamped().MatchString("started") {
		t.Error("stamped does not tell stamped log lines from bare ones")
	}
	if !boolish("Yes", "Yes", false) || boolish(" off ", " off ", true) {
		t.Error("boolish does not read yes as true and off as false")
	}
	if !shaRef().MatchString("0a1b2c3") || shaRef().MatchString("0a1b2c") || shaRef().MatchString("main") {
		t.Error("shaRef does not tell commit hashes from branch names")
	}
	if got := reference().FindAllStringSubmatch("${A} and ${env:B}", -1); len(got) != 2 || got[0][1] != "A" || got[1][1] != "env:B" {
		t.Errorf("reference matched %q", got)
	}
}
