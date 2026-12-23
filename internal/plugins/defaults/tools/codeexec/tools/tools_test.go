package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// TestCodeResultsDeclareTheirPreview verifies that execute_code declares a long preview envelope matching terminal.
func TestCodeResultsDeclareTheirPreview(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	defs := (&registrant{config: cfg}).Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("got %d tools, want 1 (%s)", len(defs), Name)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"output", "stdout", "stderr"}) ||
		!slices.Equal(p.Scalars, []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}) {
		t.Errorf("%s Preview = %+v, want Long=true with output/stdout/stderr bodies and scalars", Name, p)
	}
}

type recordingRemoteEnv struct {
	mu       sync.Mutex
	commands []string
	polled   chan struct{}
	pollOnce sync.Once
}

func (e *recordingRemoteEnv) Execute(_ context.Context, command string, _ terminal.Exec) (*terminal.Result, error) {
	e.mu.Lock()
	e.commands = append(e.commands, command)
	e.mu.Unlock()
	switch {
	case strings.Contains(command, "kernel_runner.py") && strings.Contains(command, "PID:"):
		return &terminal.Result{Output: "PID:4242\n"}, nil
	case strings.Contains(command, "kill -0") && strings.Contains(command, "ALIVE"):
		return &terminal.Result{Output: "ALIVE\n"}, nil
	case strings.Contains(command, "cell_res_"):
		if e.polled != nil {
			e.pollOnce.Do(func() { close(e.polled) })
		}
		return &terminal.Result{Output: ""}, nil
	}
	return &terminal.Result{}, nil
}

func (e *recordingRemoteEnv) killCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, cmd := range e.commands {
		if strings.Contains(cmd, "pkill -TERM -P") {
			n++
		}
	}
	return n
}

func (e *recordingRemoteEnv) Cleanup(bool) error                                   { return nil }
func (e *recordingRemoteEnv) Backend() string                                      { return "ssh" }
func (e *recordingRemoteEnv) Cwd() string                                          { return "/work" }
func (e *recordingRemoteEnv) SetCwd(string)                                        {}
func (e *recordingRemoteEnv) TempDir() string                                      { return "/tmp" }
func (e *recordingRemoteEnv) Mount() (string, string)                              { return "", "" }
func (e *recordingRemoteEnv) SandboxHome() string                                  { return "/home/u" }
func (e *recordingRemoteEnv) Persistent() bool                                     { return true }
func (e *recordingRemoteEnv) SessionScoped() bool                                  { return true }
func (e *recordingRemoteEnv) HostFiles() bool                                      { return false }
func (e *recordingRemoteEnv) FetchFile(context.Context, string, string, int) error { return nil }
func (e *recordingRemoteEnv) FetchRealpath(_ context.Context, p string) string     { return p }

func remoteTestRegistrant(t *testing.T) (*registrant, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	codeconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	r := &registrant{
		config:  cfg,
		closed:  make(chan struct{}),
		kernels: kernels{held: map[key]*localKernel{}},
		remotes: remotes{held: map[remoteKey]*remoteKernel{}},
	}
	return r, cfg
}

// TestRemoteKernelSingleKillAndPromptRelease verifies that a timed-out remote cell issues exactly one kill, and releasing a session
// during a running cell wakes cell within one poll interval and issues one kill after detach.
func TestRemoteKernelSingleKillAndPromptRelease(t *testing.T) {
	r, cfg := remoteTestRegistrant(t)
	call := &tools.Call{SessionID: "sess-1", Env: &tools.Env{Config: cfg}}
	runCfg := cellRun{set: []string{"read_file"}, timeout: 80 * time.Millisecond, maxCalls: 5}

	timeoutEnv := &recordingRemoteEnv{}
	lease := &terminal.Lease{Key: "lease-timeout", Env: timeoutEnv, Backend: terminal.Backend{Name: "ssh", Remote: true}}
	res, err := r.remoteCell(t.Context(), call, lease, "pass", runCfg, time.Now())
	if err != nil || res == nil || res.Status != "timeout" {
		t.Fatalf("timed-out remoteCell = (%+v, %v), want status timeout", res, err)
	}
	if kills := timeoutEnv.killCount(); kills != 1 {
		t.Fatalf("timed-out cell issued %d kills, want 1", kills)
	}

	releaseEnv := &recordingRemoteEnv{polled: make(chan struct{})}
	releaseLease := &terminal.Lease{Key: "lease-release", Env: releaseEnv, Backend: terminal.Backend{Name: "ssh", Remote: true}}
	longRun := cellRun{set: []string{"read_file"}, timeout: 30 * time.Second, maxCalls: 5}
	type outcome struct {
		res *result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		out, rerr := r.remoteCell(t.Context(), call, releaseLease, "pass", longRun, time.Now())
		done <- outcome{out, rerr}
	}()
	select {
	case <-releaseEnv.polled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for remote cell to start polling")
	}
	releasedAt := time.Now()
	r.release("sess-1")
	select {
	case got := <-done:
		if elapsed := time.Since(releasedAt); elapsed > cellPoll {
			t.Fatalf("released cell returned in %v, want within one poll interval (%v)", elapsed, cellPoll)
		}
		if got.err != nil || got.res == nil || !strings.Contains(got.res.Error, "Session ended") {
			t.Fatalf("released remoteCell = (%+v, %v), want session ended result", got.res, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for released remote cell to exit")
	}
	if kills := releaseEnv.killCount(); kills != 1 {
		t.Fatalf("released cell issued %d kills after detach, want 1", kills)
	}
}

// TestServeOneDropsTruncatedAndInvalidUTF8Requests verifies that serveOne does not dispatch a request cut off before a newline and
// rejects lines containing invalid UTF-8 bytes.
func TestServeOneDropsTruncatedAndInvalidUTF8Requests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	const token = "secret-token"
	var dispatched atomic.Int32
	dispatchFn := func(_ context.Context, _ string, _ json.RawMessage) string {
		dispatched.Add(1)
		return `{"ok":true}`
	}

	// Truncated request cut off by connection close (no trailing newline) must not be dispatched.
	stop1 := make(chan struct{})
	served1 := make(chan struct{})
	go func() {
		defer close(served1)
		serveOne(t.Context(), ln, token, newBudget([]string{"read_file"}, 5), stop1, dispatchFn)
	}()
	conn1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn1.Write([]byte(`{"tool":"read_file","args":{},"token":"secret-token"}`)); err != nil {
		t.Fatal(err)
	}
	conn1.Close()
	<-served1
	close(stop1)
	if n := dispatched.Load(); n != 0 {
		t.Fatalf("truncated request dispatched %d times, want 0", n)
	}

	// Complete newline-terminated line with invalid UTF-8 bytes must be rejected rather than rewritten.
	stop2 := make(chan struct{})
	served2 := make(chan struct{})
	go func() {
		defer close(served2)
		serveOne(t.Context(), ln, token, newBudget([]string{"read_file"}, 5), stop2, dispatchFn)
	}()
	conn2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(`{"tool":"read_file","args":{"path":"`), 0xff)
	bad = append(bad, []byte(`"},"token":"secret-token"}`+"\n")...)
	if _, err := conn2.Write(bad); err != nil {
		t.Fatal(err)
	}
	reply, err := bufio.NewReader(conn2).ReadString('\n')
	conn2.Close()
	<-served2
	close(stop2)
	if err != nil {
		t.Fatalf("read invalid UTF-8 response: %v", err)
	}
	if !strings.Contains(reply, "not valid JSON text") {
		t.Fatalf("invalid UTF-8 reply = %q, want invalid JSON text error", reply)
	}
	if n := dispatched.Load(); n != 0 {
		t.Fatalf("invalid UTF-8 request dispatched %d times, want 0", n)
	}
}

// TestModuleWritesStubsForTheOfferedToolsInNameOrder verifies that the generated icebath_tools module starts with its transport's header
// and defines a wrapper for each offered tool only, in name order.
func TestModuleWritesStubsForTheOfferedToolsInNameOrder(t *testing.T) {
	source := module([]string{"terminal", "read_file"}, false)
	if !strings.HasPrefix(source, socketHeader) {
		t.Fatal("socket module does not start with the socket header")
	}
	readFile := strings.Index(source, "def read_file(path: str, offset: int = 1, limit: int = 2000):\n")
	shell := strings.Index(source, "def terminal(command: str, timeout: int = None, workdir: str = None):\n")
	if readFile < 0 || shell < readFile {
		t.Errorf("module defines read_file at %d and terminal at %d, want both in name order:\n%s", readFile, shell, source[len(socketHeader):])
	}
	if !strings.Contains(source, `    return _call("terminal", {"command": command, "timeout": timeout, "workdir": workdir})`) {
		t.Errorf("terminal wrapper does not pass its arguments:\n%s", source[len(socketHeader):])
	}
	if strings.Contains(source, "def patch(") || strings.Contains(source, "def web_search(") {
		t.Errorf("module defines a tool it was not offered:\n%s", source[len(socketHeader):])
	}
	if !strings.HasPrefix(module(nil, true), fileHeader) {
		t.Error("file module does not start with the file header")
	}
}

// TestFailureHintsNameTheFixForCommonSandboxErrors verifies the hint added to a failed script for each recognized Python error, with the
// captured name put in, and an empty hint for other errors.
func TestFailureHintsNameTheFixForCommonSandboxErrors(t *testing.T) {
	for trace, want := range map[string]string{
		"ImportError: cannot import name 'web_fetch' from 'icebath_tools'": "'web_fetch' is not available inside the execute_code sandbox. " +
			"Importable tools here: read_file, terminal. For anything else, use the normal tool call instead of execute_code.",
		"NameError: name 'retry' is not defined": "Import retry before calling it: from icebath_tools import retry",
		"ModuleNotFoundError: No module named 'pandas'": "'pandas' is not installed in the sandbox interpreter. Use Python stdlib inside " +
			"execute_code, or run the code via terminal() with the project venv's python instead.",
		"TypeError: string indices must be integers": "Tool functions in the sandbox return DICTS (already parsed), so do not json.loads() " +
			"them or index them like strings. Example: read_file(path)['content'].",
		"ValueError: bad": "",
		"":                "",
	} {
		if got := failureHint(trace, []string{"terminal", "read_file"}); got != want {
			t.Errorf("failureHint(%q) = %q, want %q", trace, got, want)
		}
	}
}
