package cua

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// TestTheDriverIsSaidAsWritten verifies that env var references in driver_command resolve for execution while staying unexpanded in display output.
func TestTheDriverIsSaidAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(cuconfig.DriverCommandEnv, "")
	base := config.New(dir)
	host := terminal.New(base, hooks.New(base))
	base.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(base, nil)
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		base.Close()
	})
	program := filepath.Join(dir, "never-shown", "cua-driver")
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_TEST_DRIVER", program)
	if err := base.Set(cuconfig.DriverCommand, "${ICEBATH_TEST_DRIVER}"); err != nil {
		t.Fatal(err)
	}
	d := New(host, nil, nil)
	binary, err := d.Command(base, "")
	if err != nil || binary != program {
		t.Fatalf("Command() = %q, err = %v; want %q", binary, err, program)
	}
	if shown := d.Shown(base, binary); shown != "${ICEBATH_TEST_DRIVER}" {
		t.Fatalf("Shown() = %q, want %q", shown, "${ICEBATH_TEST_DRIVER}")
	}
	if shown := d.Shown(base, "/elsewhere/cua-driver"); shown != "/elsewhere/cua-driver" {
		t.Fatalf("Shown() = %q, want %q", shown, "/elsewhere/cua-driver")
	}
}

type fakeDeviceShell struct {
	windows  bool
	pwdW     string
	downNext bool
	endNext  bool
	scripts  []string
	calls    []string
	shots    map[string][]byte
	fetched  []string
}

func (f *fakeDeviceShell) Unasked(context.Context) bool { return true }

func (f *fakeDeviceShell) ShellPath(p string) string {
	return deviceShellPath(p, f.windows)
}

func (f *fakeDeviceShell) Execute(_ context.Context, script string, opts terminal.Exec) (*terminal.Result, error) {
	f.scripts = append(f.scripts, script)
	// Only the words a shell would split or expand are quoted in a script (strs.Quote), so the driver's verbs stand bare in it.
	if opts.Stdin != nil && strings.Contains(script, " mcp ") {
		reply := `{"jsonrpc":"2.0","id":2,"result":{"tools":[` +
			`{"name":"start_session","inputSchema":{"properties":{"session":{"type":"string"}}}},` +
			`{"name":"end_session","inputSchema":{"properties":{"session":{"type":"string"}}}},` +
			`{"name":"get_window_state","inputSchema":{"properties":{"screenshot_out_file":{"type":"string"}}}},` +
			`{"name":"list_apps","inputSchema":{"properties":{"session":{"type":"string"}}}}` +
			`]}}` + "\n"
		return &terminal.Result{Output: reply, Code: 0}, nil
	}
	if strings.Contains(script, " status ") {
		out := ""
		if f.pwdW != "" && strings.Contains(script, deviceWinTempMark) {
			out = deviceWinTempMark + f.pwdW + "\n"
		}
		return &terminal.Result{Output: out, Code: 0}, nil
	}
	if strings.Contains(script, " call ") {
		if f.downNext {
			f.downNext = false
			return &terminal.Result{Output: "cua-driver daemon is not running", Code: 1}, nil
		}
		for _, tool := range []string{"start_session", "end_session", "get_window_state", "list_apps"} {
			needle := " call " + tool + " '"
			_, after, ok := strings.Cut(script, needle)
			if !ok {
				continue
			}
			f.calls = append(f.calls, tool)
			rawJSON, _, _ := strings.Cut(after, "' --socket ")
			var payload map[string]any
			_ = json.Unmarshal([]byte(rawJSON), &payload)
			if f.endNext && tool != "start_session" {
				f.endNext = false
				return &terminal.Result{Output: `{"isError":true,"message":"Session has ended; call start_session first."}`, Code: 0}, nil
			}
			if tool == "get_window_state" {
				shot, _ := payload["screenshot_out_file"].(string)
				if f.shots == nil {
					f.shots = map[string][]byte{}
				}
				f.shots[shot] = []byte("PNGDATA")
				resp, _ := json.Marshal(map[string]any{"ok": true, "screenshot_file_path": shot, "tree_markdown": "", "element_count": 0})
				return &terminal.Result{Output: string(resp), Code: 0}, nil
			}
			return &terminal.Result{Output: `{"ok":true}`, Code: 0}, nil
		}
	}
	return &terminal.Result{Code: 0}, nil
}

func (f *fakeDeviceShell) FetchFile(_ context.Context, remote, local string, _ int) error {
	f.fetched = append(f.fetched, remote)
	return os.WriteFile(local, f.shots[remote], 0o600)
}

// TestRemoteDeviceWindowsAndSessionRecovery verifies Windows named pipes, native screenshot paths, daemon restart redeclaration, and ended-session revival.
func TestRemoteDeviceWindowsAndSessionRecovery(t *testing.T) {
	dir := t.TempDir()
	base := config.New(dir)
	base.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(base, nil)
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })

	drv := New(nil, nil, nil)
	shell := &fakeDeviceShell{windows: true}
	b, err := drv.Device(base, shell, "/c/Users/alice/AppData/Local/Temp", true, cuconfig.Standard)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.session.remote.socket, `\\.\pipe\icebath-cua-`) {
		t.Fatalf("windows socket = %q, want named pipe", b.session.remote.socket)
	}
	if !strings.HasPrefix(b.session.remote.state, "/c/Users/alice/AppData/Local/Temp/icua-") {
		t.Fatalf("windows state prefix = %q, want Git Bash temp path", b.session.remote.state)
	}
	for _, script := range shell.scripts {
		if strings.Contains(script, "cua-driver") && !strings.Contains(script, "cua-driver.exe") {
			t.Fatalf("windows command did not invoke cua-driver.exe: %s", script)
		}
		if strings.Contains(script, ".sock") {
			t.Fatalf("unexpected Unix .sock path in windows script: %s", script)
		}
	}
	if strings.Contains(b.session.remote.heartbeat(), `\\.\pipe\`) || strings.Contains(b.session.remote.logFile(), `\\.\pipe\`) {
		t.Fatalf("heartbeat=%s log=%s must not live under named pipe namespace", b.session.remote.heartbeat(), b.session.remote.logFile())
	}

	res, err := b.session.call(ctx, "get_window_state", map[string]any{"session": b.label}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(shell.fetched) != 1 || !strings.HasPrefix(shell.fetched[0], `C:\Users\alice\AppData\Local\Temp\icebath-cua-shot-`) {
		t.Fatalf("fetched = %v, want native Windows screenshot path", shell.fetched)
	}
	if len(res.Images) != 1 || res.Images[0] != base64.StdEncoding.EncodeToString([]byte("PNGDATA")) {
		t.Fatalf("images = %v, want base64 PNGDATA", res.Images)
	}
	lastScript := shell.scripts[len(shell.scripts)-1]
	if !strings.HasPrefix(lastScript, "rm -f /c/Users/alice/AppData/Local/Temp/icebath-cua-shot-") {
		t.Fatalf("cleanup script = %q, want Git Bash path removal", lastScript)
	}

	// Simulate remote daemon death followed by automatic restart and start_session redeclaration.
	b.tokens[1] = "tok-stale"
	shell.downNext = true
	if _, err := b.session.call(ctx, "list_apps", map[string]any{"session": b.label}, 0); err == nil {
		t.Fatal("expected error when remote daemon stops")
	}
	shell.calls = nil
	if _, err := b.session.call(ctx, "list_apps", map[string]any{"session": b.label}, 0); err != nil {
		t.Fatal(err)
	}
	if len(b.tokens) != 0 {
		t.Fatalf("expected stale element tokens to reset on daemon restart, got %v", b.tokens)
	}
	if !slices.Equal(shell.calls, []string{"start_session", "list_apps"}) {
		t.Fatalf("calls after daemon restart = %v, want [start_session list_apps]", shell.calls)
	}

	// Simulate ended-session rejection revived in remoteCall.
	shell.calls = nil
	shell.endNext = true
	res, err = b.session.call(ctx, "list_apps", map[string]any{"session": b.label}, 0)
	if err != nil || res.IsError {
		t.Fatalf("ended-session revival result=%+v err=%v", res, err)
	}
	if !slices.Equal(shell.calls, []string{"list_apps", "start_session", "list_apps"}) {
		t.Fatalf("calls during ended-session revival = %v, want [list_apps start_session list_apps]", shell.calls)
	}

	// Verify /tmp fallback on Windows resolves nativeTemp via pwd -W during start.
	fallbackShell := &fakeDeviceShell{windows: true, pwdW: "C:/Users/bob/AppData/Local/Temp"}
	fb, err := drv.Device(base, fallbackShell, "/tmp", true, cuconfig.Standard)
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if fb.session.remote.nativeTemp != `C:\Users\bob\AppData\Local\Temp` {
		t.Fatalf("resolved nativeTemp = %q, want C:\\Users\\bob\\AppData\\Local\\Temp", fb.session.remote.nativeTemp)
	}
	if err := b.Stop(); err != nil {
		t.Fatal(err)
	}
	stopScript := shell.scripts[len(shell.scripts)-1]
	if strings.Contains(stopScript, "rm -f") && strings.Contains(stopScript, `rm -f `+`'`) && strings.HasSuffix(stopScript, b.session.remote.socket+"'") {
		t.Fatalf("windows stop script must not rm named pipe: %s", stopScript)
	}
}

// TestDeviceListIsTheEncodedHandshake verifies that the handshake piped to cua-driver mcp on the user's computer is the initialize request,
// the initialized notification and tools/list, one per line, each written the way encoding/json writes the message as a map.
func TestDeviceListIsTheEncodedHandshake(t *testing.T) {
	var want strings.Builder
	for _, m := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "icebath", "version": "1"}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
	} {
		line, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		want.Write(line)
		want.WriteByte('\n')
	}
	if deviceList != want.String() {
		t.Errorf("deviceList = %q, want %q", deviceList, want.String())
	}
}

// TestDevicePathsFollowTheDrive verifies that Windows drive paths become Git Bash paths for the remote shell, that Git Bash, Cygwin and
// WSL drive paths become Windows paths for native programs, and that paths on other computers stay as written.
func TestDevicePathsFollowTheDrive(t *testing.T) {
	for _, c := range []struct{ path, shell, native string }{
		{`C:\Users\alice`, "/c/Users/alice", `C:\Users\alice`},
		{"D:", "/d/", `D:\`},
		{"/c/Users/bob", "/c/Users/bob", `C:\Users\bob`},
		{"/mnt/d", "/mnt/d", `D:\`},
		{"/cygdrive/e/data", "/cygdrive/e/data", `E:\data`},
	} {
		if got := deviceShellPath(c.path, true); got != c.shell {
			t.Errorf("deviceShellPath(%q) = %q, want %q", c.path, got, c.shell)
		}
		if got := deviceNativePath(c.path, true); got != c.native {
			t.Errorf("deviceNativePath(%q) = %q, want %q", c.path, got, c.native)
		}
	}
	if shell, native := deviceShellPath(`C:\Users`, false), deviceNativePath("/c/Users", false); shell != `C:\Users` || native != "/c/Users" {
		t.Errorf("paths on a computer without Windows = %q, %q, want them unchanged", shell, native)
	}
}

// TestManifestReasonHoldsTheContract verifies that a driver manifest passes only with version 0.20.0 or newer, its MCP invocation and
// every flag that the mcp, serve and stop subcommands require.
func TestManifestReasonHoldsTheContract(t *testing.T) {
	flags := func(names ...string) []any {
		var out []any
		for _, name := range names {
			out = append(out, map[string]any{"name": name})
		}
		return out
	}
	manifest := map[string]any{"binary_version": "0.20.3-beta+x", "mcp_invocation": map[string]any{"args": []any{"mcp"}}, "subcommands": []any{
		map[string]any{"name": "mcp", "args": flags("--socket", "--grant")},
		map[string]any{"name": "serve", "args": flags("--socket", "--permission-mode", "--capability-manifest", "--approve-capability-manifest",
			"--embedded")},
	}}
	if got := manifestReason(manifest); got != "missing required CLI options: stop --socket" {
		t.Errorf("manifestReason without stop = %q, want the missing stop --socket", got)
	}
	manifest["subcommands"] = append(manifest["subcommands"].([]any), map[string]any{"name": "stop", "args": flags("--socket")})
	if got := manifestReason(manifest); got != "" {
		t.Errorf("manifestReason(full manifest) = %q, want an empty reason", got)
	}
	for version, want := range map[string]string{"0.19.9": "requires cua-driver 0.20.0 or newer", "unknown": "missing binary_version in manifest",
		"v1.0.0": "missing mcp_invocation args in manifest"} {
		if got := manifestReason(map[string]any{"binary_version": version}); got != want {
			t.Errorf("manifestReason with version %q = %q, want %q", version, got, want)
		}
	}
	if got := manifestReason(nil); got != "missing manifest output" {
		t.Errorf("manifestReason(nil) = %q, want missing manifest output", got)
	}
}

// TestDoctorReportSaysVerdictsAndChecks verifies that the health report summary says the overall verdict in its tone, prints each check
// in its status tone, and adds the tccutil reset hint to a failed macOS permission check.
func TestDoctorReportSaysVerdictsAndChecks(t *testing.T) {
	type line struct {
		text string
		tone Tone
	}
	r := map[string]any{"platform": "linux", "driver_version": "0.21.0", "overall": "degraded", "checks": []any{
		map[string]any{"name": "socket", "status": "pass", "message": "listening"},
		map[string]any{"name": "tcc_accessibility", "status": "fail", "message": "not granted"},
		map[string]any{"name": "wayland", "status": "skip", "message": "not on Wayland"},
		map[string]any{"name": "probe", "status": "odd", "message": "unclear"},
	}}
	staleGrantGuard(r)
	var said []line
	sayReport(func(text string, tone Tone) { said = append(said, line{text, tone}) }, r, map[string]any{}, nil)
	want := []line{
		{"cua-driver 0.21.0 on Linux is partially working.", Warn},
		{"  socket: listening", Good},
		{"  tcc_accessibility: not granted", Bad},
		{"    " + strings.TrimSpace(staleGrantHint("accessibility")), Dim},
		{"  Skipped wayland: not on Wayland", Dim},
		{"  probe: unclear", Plain},
	}
	if !slices.Equal(said, want) {
		t.Errorf("sayReport said %+v, want %+v", said, want)
	}
	for text, want := range map[string]string{"cua-driver 0.21.4 (build 7)": "0.21.4", "v2.1-beta": "2.1-beta", "Dev Build": "dev build", "": ""} {
		if got := tokenOf(text); got != want {
			t.Errorf("tokenOf(%q) = %q, want %q", text, got, want)
		}
	}
	if m := versionRe().FindStringSubmatch("cua-driver 0.21.4-rc.1 (abc)"); m == nil || m[1] != "0.21.4-rc.1" {
		t.Errorf("version match = %q, want 0.21.4-rc.1", m)
	}
}

// TestUnknownOutcomeNamesTheCall verifies that a call that cannot be replayed reports the message for its code with the tool named in it.
func TestUnknownOutcomeNamesTheCall(t *testing.T) {
	res := unknownOutcome("click", errors.New("broken pipe"), "transport_outcome_unknown")
	want := "cua-driver transport failed during click. The action outcome is unknown, so icebath did not replay it. Take fresh state before " +
		"deciding whether to act again."
	if !res.IsError || res.Data != want || res.Structured["code"] != "transport_outcome_unknown" || res.Structured["detail"] != "broken pipe" {
		t.Errorf("transport outcome = %+v, want message %q", res, want)
	}
	res = unknownOutcome("type", errors.New("deadline"), "timeout_outcome_unknown")
	if text, _ := res.Data.(string); !strings.HasPrefix(text, "cua-driver MCP call type timed out. The action outcome is unknown") {
		t.Errorf("timeout outcome message = %q, want the type call named", text)
	}
}
