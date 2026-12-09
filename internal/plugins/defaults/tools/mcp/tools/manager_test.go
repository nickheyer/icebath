package tools

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/mcp"
)

// logged returns what the package logs from the call until the test ends, one JSON line for each record
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// record returns the fields of the one logged record whose message starts with the text, and fails the test when no record does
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

// TestFailedConnectLogsServerTextSafely checks the log line of a failed connect against upstream _stderr_tail_note: the lines that the
// child wrote since its last start follow the failure, indented under their heading, without the credential and the TAG characters that
// the child put in them, with the value of a reference in the settings shown as the reference, and with the command of the server.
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
		t.Errorf("the failed connect logs %q, want %q", got, want)
	}
	if fields["error"] != "The server closed the connection." || fields["command"] != "/opt/${SRV_HOME}/run" || fields["server"] != "srv" {
		t.Errorf("the failed connect logs the fields %v", fields)
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || strings.Contains(line, "alpha-rendered") || tagged(line) {
		t.Errorf("the failed connect logs the credential, a rendered value or a TAG character: %q", line)
	}
	if note := stderrNote(&spec{Name: "absent"}, path); note != "" {
		t.Errorf("a server that wrote nothing since its start gets the note %q", note)
	}
	if note := stderrNote(s, filepath.Join(t.TempDir(), "missing.log")); note != "" {
		t.Errorf("a missing stderr log gives the note %q", note)
	}
}

// TestUnsetValueFailsWithoutConnecting checks a server whose arguments name a value that is not set: its connect fails before anything
// starts, it is no longer connecting, so the next discovery tries it again, and it stands as failed with the name of the value.
func TestUnsetValueFailsWithoutConnecting(t *testing.T) {
	t.Setenv("MCP_MANAGER_UNSET", "")
	m, cfg, _ := managed(t, "tools:\n  mcp:\n    servers:\n      unset:\n        command: run\n        args: --token ${MCP_MANAGER_UNSET}\n")
	p := m.pool(cfg)
	p.connectAll(t.Context(), map[string]*spec{"unset": p.specs()["unset"]})
	p.mu.Lock()
	connecting := p.connecting["unset"]
	p.mu.Unlock()
	if connecting {
		t.Fatal("a server refused for an unset value is still connecting")
	}
	if got := namesOf(p.awaiting()); !slices.Contains(got, "unset") {
		t.Errorf("the next discovery tries %v", got)
	}
	var found bool
	for _, status := range m.Status(cfg) {
		if status.Name != "unset" {
			continue
		}
		found = true
		if status.State != "failed" || !strings.Contains(status.Error, "MCP_MANAGER_UNSET") {
			t.Errorf("the server stands as %q with %q", status.State, status.Error)
		}
	}
	if !found {
		t.Error("the server is not among those the profile has")
	}
}

// TestStoppedConnectKeepsNoFailure checks a server stopped while it connects, as a change of its settings or a reconnect stops it: its
// start ends with no failure, strike or cooldown kept for it, and it is no longer connecting, so the next discovery connects it at once
// with its settings as they read then.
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
	// The requests the origin holds end before it closes, as a server waits for its open requests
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
	// What a drop does while the server starts: the server leaves the pool and is told to stop
	p.mu.Lock()
	srv := p.servers["slow"]
	delete(p.servers, "slow")
	p.mu.Unlock()
	srv.mu.Lock()
	close(srv.stop)
	srv.mu.Unlock()
	free()
	if err := <-ended; err == nil {
		t.Fatal("a server stopped while it connected was kept")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, cooling := p.cooldown["slow"]
	if p.failures["slow"] != "" || cooling || p.strikes["slow"] != 0 || p.connecting["slow"] || p.servers["slow"] != nil {
		t.Errorf("the stopped server keeps the failure %q, cooldown %v, %d strikes, connecting %v", p.failures["slow"], cooling,
			p.strikes["slow"], p.connecting["slow"])
	}
}

// TestStoppedProfileStartsNoServer checks a connect that reaches a pool whose profile stopped or was deleted meanwhile, as a change of the
// settings followed at that moment does: nothing starts, nothing is kept in the pool, the server is no longer connecting, and the profile
// gets a pool of its own again the next time it is asked for.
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
		t.Fatalf("a server of a stopped profile connects with %v", err)
	}
	p.mu.Lock()
	kept, connecting := p.servers["late"], p.connecting["late"]
	p.mu.Unlock()
	if kept != nil || connecting {
		t.Errorf("the stopped profile keeps the server %v, connecting %v", kept, connecting)
	}
	if m.pool(cfg) == p {
		t.Error("the stopped profile is asked for its old pool")
	}
}

// TestFailedConnectWithoutACommandLogsNone checks that a server reached at an address logs no command.
func TestFailedConnectWithoutACommandLogsNone(t *testing.T) {
	m, cfg, _ := managed(t, "")
	out := logged(t)
	m.pool(cfg).logFailure(&spec{Name: "remote", URL: "https://srv.test/mcp"}, "The server refused the connection.")
	fields := record(t, out, "MCP server failed to connect")
	if _, ok := fields["command"]; ok || fields[zerolog.MessageFieldName] != "MCP server failed to connect" {
		t.Errorf("a server reached at an address logs %v", fields)
	}
}

// TestDroppedToolsLogSafely checks the log line for the cached tools that a lazily started server no longer serves: the tool names that
// the server chose show without the credential and the TAG characters in them, and a tool it still serves is not named.
func TestDroppedToolsLogSafely(t *testing.T) {
	lazy := &server{name: "srv", cached: []*mcp.Tool{{Name: "kept"}, {Name: "fetch" + hiddenOrder + " token=secretvalue"}}}
	live := &server{name: "srv", state: stateRecycled, tools: []*mcp.Tool{{Name: "kept"}}}
	out := logged(t)
	(&pool{}).dropPhantoms(lazy, live)
	fields := record(t, out, "MCP server no longer serves tools")
	if fields["tools"] != "fetch [REDACTED]" {
		t.Errorf("the dropped tools are logged as %q", fields["tools"])
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("the dropped tools log the credential or a TAG character: %q", line)
	}
}
