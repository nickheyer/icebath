package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	lex "github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// preparing creates a test registrant with default profile config and no sudo password.
func preparing(t *testing.T) (*registrant, *config.Config, *approvals.Approvals) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	// An exported empty SUDO_PASSWORD is a configured empty password (one empty line per sudo), so the variable is removed
	// entirely; t.Setenv restores it after the test.
	t.Setenv("SUDO_PASSWORD", "")
	os.Unsetenv("SUDO_PASSWORD")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	cfg := config.New(dir)
	points := hooks.New(cfg)
	host := terminal.New(cfg, points)
	checks := approvals.New(cfg, &auxiliary.Auxiliary{}, points)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// Register a local default backend and an isolated sandbox backend.
	host.Register(places{{Name: cfg.GetString(terminalconfig.Backend), Title: "Here"}, {Name: "box", Title: "Box", Isolated: true}})
	// The skills registry is the one production gives the tool: the skill lock reads it for every command and for text typed into a process.
	return &registrant{host: host, config: cfg, approvals: checks, skills: &skills.Registry{}, tools: &tools.Registry{}, hooks: points}, cfg, checks
}

// places is a mock backend provider for tests.
type places []terminal.Backend

func (p places) Backends() []terminal.Backend { return p }

// asking records command approval check invocations and returns a fixed verdict.
type asking struct {
	asked   int
	verdict tools.Verdict
	// Command, directory, and isolation from the last check call.
	command, cwd string
	isolated     bool
	// Optional callback executed during check (e.g., to cancel context).
	during func()
}

func (a *asking) check(_ context.Context, command, cwd string, isolated bool, _ string) tools.Verdict {
	a.asked++
	a.command, a.cwd, a.isolated = command, cwd, isolated
	if a.during != nil {
		a.during()
	}
	return a.verdict
}

// preparedCall creates a terminal tool call with a pre-computed approval decision.
func preparedCall(cfg *config.Config, check *asking, p *tools.Prepared) *tools.Call {
	return &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Command: check.check}, Prepared: p}
}

// refusalResult decodes a terminal refusal JSON payload.
type refusalResult struct {
	Error  string `json:"error"`
	Status string `json:"status"`
}

func refusalOf(t *testing.T, text string) refusalResult {
	t.Helper()
	var out refusalResult
	if text == "" {
		return out
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("refusal is not valid JSON: %s", text)
	}
	return out
}

// refusing returns a mock approval checker that rejects every command.
func refusing() *asking {
	return &asking{verdict: tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: asked again.", Outcome: "denied"}}}
}

// TestADecisionMadeAheadIsUsedOnceForTheSameCommand verifies that a pre-computed decision
// is consumed once only when command, workdir, and isolation match.
func TestADecisionMadeAheadIsUsedOnceForTheSameCommand(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	cwd := t.TempDir()
	const command = "rm -rf build/"
	yes := tools.Verdict{User: true, Note: "Command required approval (recursive delete) and was approved by the user."}

	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: yes})
	refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, "")
	if refusal != "" || note != yes.Note || check.asked != 0 || call.Prepared != nil {
		t.Fatalf("prepared decision gave %q / %q after %d asks, remaining prepared=%+v", refusal, note, check.asked, call.Prepared)
	}
	refusal, note = r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, "")
	if got := refusalOf(t, refusal); got.Error != "BLOCKED: asked again." || got.Status != "blocked" || note != "" || check.asked != 1 {
		t.Fatalf("second approve gave %+v / %q after %d asks", got, note, check.asked)
	}

	cases := []struct {
		name     string
		key      string
		req      request
		command  string
		isolated bool
	}{
		{"different command", preparedKey(command, "", false), request{command: "rm -rf build"}, "rm -rf build", false},
		{"command with trailing space", preparedKey(command, "", false), request{command: command + " "}, command + " ", false},
		{"different workdir", preparedKey(command, "", false), request{command: command, workdir: "sub"}, command, false},
		{"missing workdir", preparedKey(command, "sub", false), request{command: command}, command, false},
		{"isolated vs local backend", preparedKey(command, "", false), request{command: command}, command, true},
		{"local vs isolated backend", preparedKey(command, "", true), request{command: command}, command, false},
	}
	for _, c := range cases {
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: c.key, Verdict: yes})
		refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: c.isolated}}, c.req, c.command, cwd, "")
		if refusalOf(t, refusal).Error != "BLOCKED: asked again." || check.asked != 1 || call.Prepared != nil {
			t.Errorf("%s: prepared decision was reused (%d asks) or retained: %+v", c.name, check.asked, call.Prepared)
		}
		if check.command != c.command || check.cwd != cwd || check.isolated != c.isolated {
			t.Errorf("%s: check received (%q, %q, isolated=%v)", c.name, check.command, check.cwd, check.isolated)
		}
	}
	// Matching workdir and isolation should consume the prepared decision.
	check = refusing()
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "sub", true), Verdict: yes})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: command, workdir: "sub"}, command,
		cwd, ""); refusal != "" || check.asked != 0 {
		t.Fatalf("matching prepared decision on isolated backend was rejected: %s", refusal)
	}
}

// TestAPolicyYesIsNeverReused verifies that non-user/non-smart policy approvals are re-evaluated at execution time.
func TestAPolicyYesIsNeverReused(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	const command = "rm -rf build/"
	for _, yes := range []tools.Verdict{
		{Policy: true},
		{Policy: true, Note: "Command was flagged (recursive delete) and auto-approved by the approvals.allowlist entry `rm *` in config.yaml."},
		{},
	} {
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: yes})
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir(), "")
		if refusalOf(t, refusal).Error != "BLOCKED: asked again." || note != "" || check.asked != 1 || call.Prepared != nil {
			t.Errorf("policy verdict %+v was reused: %q after %d asks", yes, refusal, check.asked)
		}
	}
}

// TestAReviewersYesHoldsOnlyWhileTheModeIsSmart verifies that smart approvals are reused only when smart mode remains active.
func TestAReviewersYesHoldsOnlyWhileTheModeIsSmart(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	const command = "rm -rf build/"
	yes := tools.Verdict{Smart: true, Note: "Command was flagged (recursive delete) and auto-approved by smart approval."}
	for _, mode := range []struct {
		value string
		used  bool
	}{{approvalsconfig.Smart, true}, {approvalsconfig.Manual, false}, {approvalsconfig.Off, false}, {approvalsconfig.Smart, true}} {
		if err := cfg.Set(approvalsconfig.Mode, mode.value); err != nil {
			t.Fatal(err)
		}
		if approvals.Mode(cfg) != mode.value {
			t.Fatalf("mode = %q, want %q", approvals.Mode(cfg), mode.value)
		}
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: yes})
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir(), "")
		if used := refusal == "" && note == yes.Note && check.asked == 0; used != mode.used {
			t.Errorf("mode %s: smart approval used=%v, want %v (%q after %d asks)", mode.value, used, mode.used, refusal, check.asked)
		}
	}
}

// TestARefusalMadeAheadStandsUnlessAFloorMadeIt verifies that prepared refusals remain in effect unless produced by a floor rule.
func TestARefusalMadeAheadStandsUnlessAFloorMadeIt(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	const command = "rm -rf build/"
	for _, outcome := range []string{"denied", "timeout", "cancelled", "blocked", "notify_failed", "unrecognized_answer"} {
		check := &asking{verdict: tools.Verdict{Policy: true}}
		no := tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: refused ahead (" + outcome + ").", Outcome: outcome}}
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: no})
		refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir(), "")
		if got := refusalOf(t, refusal); got.Error != no.Refusal.Message || check.asked != 0 {
			t.Errorf("prepared %s refusal gave %+v after %d asks", outcome, got, check.asked)
		}
	}
	for _, outcome := range []string{"hardline", "user_deny"} {
		check := &asking{verdict: tools.Verdict{Policy: true}}
		no := tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: a floor ahead.", Outcome: outcome}}
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: no})
		cwd := t.TempDir()
		refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, "")
		if refusal != "" || check.asked != 1 || check.cwd != cwd {
			t.Errorf("prepared %s refusal was not re-evaluated in %s: %q after %d asks in %q", outcome, cwd, refusal, check.asked, check.cwd)
		}
	}
}

// programDelete returns the parent directory of the running binary and a command deleting the binary directory.
func programDelete(t *testing.T) (parent, command string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(exe)
	return filepath.Dir(dir), "rm -rf " + filepath.Base(dir)
}

// TestTheFloorsRunAgainInTheRealFolder verifies that hardline and deny rules are re-evaluated in the actual execution directory.
func TestTheFloorsRunAgainInTheRealFolder(t *testing.T) {
	r, cfg, checks := preparing(t)
	ctx := context.Background()
	parent, deletion := programDelete(t)
	for _, yes := range []tools.Verdict{{User: true, Note: "approved by the user"}, {Smart: true, Note: "approved by the reviewer"}} {
		if err := cfg.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
			t.Fatal(err)
		}
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(deletion, "", false), Verdict: yes})
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: deletion}, deletion, parent, "")
		got := refusalOf(t, refusal)
		if !strings.HasPrefix(got.Error, "BLOCKED (hardline): ") || !strings.Contains(got.Error, "own icebath binary") || got.Status != "blocked" ||
			note != "" || check.asked != 0 {
			t.Errorf("prepared verdict %+v gave %+v in binary parent after %d asks", yes, got, check.asked)
		}
		call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(deletion, "", false), Verdict: yes})
		if refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: deletion}, deletion, t.TempDir(), ""); refusal != "" ||
			note != yes.Note {
			t.Errorf("prepared verdict %+v failed in safe temp directory: %s", yes, refusal)
		}
	}

	// Deny rule added after the pre-approval decision.
	const push = "git push --force origin main"
	if err := cfg.Set(approvalsconfig.Deny, []any{"git push --force*"}); err != nil {
		t.Fatal(err)
	}
	if v := checks.Preconfirmed(ctx, approvals.Context{Config: cfg}, push, "", false); v.Refusal == nil || v.Refusal.Outcome != "user_deny" {
		t.Fatalf("deny rule did not reject push: %+v", v)
	}
	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(push, "", false), Verdict: tools.Verdict{User: true}})
	refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: push}, push, t.TempDir(), "")
	if got := refusalOf(t, refusal); !strings.Contains(got.Error, "'git push --force*'") || check.asked != 0 {
		t.Fatalf("prepared approval bypassed deny rule: %+v after %d asks", got, check.asked)
	}
	// On an isolated backend the host binary path is unreachable, while deny rules still apply.
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(deletion, "", true), Verdict: tools.Verdict{User: true, Note: "isolated"}})
	if refusal, note := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: deletion}, deletion,
		parent, ""); refusal != "" || note != "isolated" {
		t.Fatalf("prepared approval failed on isolated backend: %s", refusal)
	}
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(push, "", true), Verdict: tools.Verdict{User: true}})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: push}, push,
		parent, ""); !strings.Contains(refusalOf(t, refusal).Error, "'git push --force*'") {
		t.Fatalf("prepared approval on isolated backend bypassed deny rule: %s", refusal)
	}
	// A bound backend (device="user") gets its consent on the client, so approve does not re-prompt on the server, while deny rules still apply.
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Command: check.check}}
	if refusal, note := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Bound: true}}, request{command: deletion}, deletion,
		parent, ""); refusal != "" || note != "" || check.asked != 0 {
		t.Fatalf("bound backend approve gave %q / %q after %d asks", refusal, note, check.asked)
	}
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Bound: true}}, request{command: push}, push,
		parent, ""); !strings.Contains(refusalOf(t, refusal).Error, "'git push --force*'") || check.asked != 0 {
		t.Fatalf("bound backend bypassed deny rule: %s after %d asks", refusal, check.asked)
	}
}

// TestACommandTooComplexToReadStandsOnAPersonsYesAlone verifies that commands exceeding scanner limits honor user approval but not smart approval.
func TestACommandTooComplexToReadStandsOnAPersonsYesAlone(t *testing.T) {
	r, cfg, checks := preparing(t)
	ctx := context.Background()
	unread := ""
	line := `v=$(grep -o "[^\"]*" f)`
	for _, lines := range []int{500, 1000, 2000, 4000} {
		command := strings.TrimSuffix(strings.Repeat(line+"\n", lines), "\n")
		if v := checks.Preconfirmed(ctx, approvals.Context{Config: cfg}, command, "", false); v.Refusal != nil && v.Refusal.Outcome == "blocked" {
			unread = command
			break
		}
	}
	if unread == "" {
		t.Fatal("failed to construct command exceeding scanner budget")
	}
	if err := cfg.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(unread, "", false), Verdict: tools.Verdict{User: true, Note: "approved"}})
	if refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: unread}, unread, t.TempDir(), ""); refusal != "" || note != "approved" ||
		check.asked != 0 {
		t.Fatalf("user approval for unscannable command gave %q after %d asks", refusal, check.asked)
	}
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(unread, "", false), Verdict: tools.Verdict{Smart: true, Note: "approved"}})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: unread}, unread, t.TempDir(), ""); refusalOf(t, refusal).Error !=
		"BLOCKED: asked again." || check.asked != 1 {
		t.Fatalf("smart approval for unscannable command gave %q after %d asks", refusal, check.asked)
	}
}

// TestNoApprovalSystemRunsNothing verifies that commands fail when no approval checker is configured.
func TestNoApprovalSystemRunsNothing(t *testing.T) {
	r, cfg, _ := preparing(t)
	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg},
		Prepared: &tools.Prepared{Key: preparedKey("ls", "", false), Verdict: tools.Verdict{User: true}}}
	refusal, _ := r.approve(context.Background(), call, &terminal.Lease{}, request{command: "ls"}, "ls", t.TempDir(), "")
	if got := refusalOf(t, refusal); got.Error != "Command not run: no approval system can check it in this session." || got.Status != "blocked" {
		t.Fatalf("call without approval system gave %+v", got)
	}
}

// TestPrepareJudgesTheCommandThatWillRun verifies that prepare evaluates valid calls in the resolved working directory and skips invalid or cancelled calls.
func TestPrepareJudgesTheCommandThatWillRun(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	cwd := t.TempDir()
	cases := []struct {
		name             string
		args             map[string]any
		command, workdir string
		startsIn         string
	}{
		{"plain command", map[string]any{"command": "rm -rf build/"}, "rm -rf build/", "", cwd},
		{"relative workdir", map[string]any{"command": "ls", "workdir": "sub"}, "ls", "sub", filepath.Join(cwd, "sub")},
		{"absolute workdir", map[string]any{"command": "ls", "workdir": "/srv/x"}, "ls", "/srv/x", "/srv/x"},
		{"home workdir", map[string]any{"command": "ls", "workdir": "~/x"}, "ls", "~/x", "~/x"},
		{"background command", map[string]any{"command": "sleep 5", "background": true}, "sleep 5", "", cwd},
		{"foreground command ending in &", map[string]any{"command": "sleep 5 &"}, "sleep 5", "", cwd},
		{"positive timeout", map[string]any{"command": "ls", "timeout": 30}, "ls", "", cwd},
		{"agent device", map[string]any{"command": "ls", "device": "agent"}, "ls", "", cwd},
	}
	for _, c := range cases {
		check := &asking{verdict: tools.Verdict{User: true, Note: "yes"}}
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: c.args}
		p, ok := r.prepare(ctx, call)
		if !ok || p.Key != preparedKey(c.command, c.workdir, false) || !p.Verdict.User || p.Verdict.Note != "yes" {
			t.Errorf("%s: prepared=%+v ok=%v", c.name, p, ok)
			continue
		}
		if check.asked != 1 || check.command != c.command || check.cwd != c.startsIn || check.isolated {
			t.Errorf("%s: asked %d times for %q in %q (isolated=%v)", c.name, check.asked, check.command, check.cwd, check.isolated)
		}
		if call.Prepared != nil {
			t.Errorf("%s: prepare mutated call.Prepared directly", c.name)
		}
	}
	// Raw JSON arguments should be decoded when Args is nil.
	check := &asking{verdict: tools.Verdict{User: true}}
	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, RawArgs: `{"command":"ls -la"}`}
	if p, ok := r.prepare(ctx, call); !ok || p.Key != preparedKey("ls -la", "", false) {
		t.Errorf("raw JSON args gave %+v, ok=%v", p, ok)
	}

	refusedBefore := []struct {
		name string
		args map[string]any
		raw  string
	}{
		{"missing command", map[string]any{}, ""},
		{"code instead of command", map[string]any{"code": "print(1)"}, ""},
		{"non-string command", map[string]any{"command": 5}, ""},
		{"zero timeout", map[string]any{"command": "ls", "timeout": 0}, ""},
		{"negative timeout", map[string]any{"command": "ls", "timeout": -1}, ""},
		{"workdir with separator", map[string]any{"command": "ls", "workdir": "a;b"}, ""},
		{"workdir with substitution", map[string]any{"command": "ls", "workdir": "$(id)"}, ""},
		{"foreground notify", map[string]any{"command": "ls", "notify": true}, ""},
		{"foreground pty", map[string]any{"command": "ls", "pty": true}, ""},
		{"foreground long-lived server", map[string]any{"command": "npm run dev"}, ""},
		{"foreground background wrapper", map[string]any{"command": "nohup ./serve"}, ""},
		{"foreground inline &", map[string]any{"command": "sleep 5 & echo done"}, ""},
		{"user device", map[string]any{"command": "rm -rf build", "device": "user"}, ""},
		{"invalid device", map[string]any{"command": "ls", "device": "other"}, ""},
		{"non-string device", map[string]any{"command": "ls", "device": 7}, ""},
		{"invalid JSON", nil, "{not json"},
	}
	for _, c := range refusedBefore {
		check := &asking{verdict: tools.Verdict{User: true}}
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: c.args, RawArgs: c.raw}
		if p, ok := r.prepare(ctx, call); ok || check.asked != 0 {
			t.Errorf("%s: prepared=%+v after %d asks", c.name, p, check.asked)
		}
	}

	// Cancelled prepare calls must not return a prepared decision.
	cancelled, cancel := context.WithCancel(ctx)
	check = &asking{verdict: tools.Verdict{User: true}, during: cancel}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(cancelled, call); ok || check.asked != 1 {
		t.Errorf("cancelled prepare returned %+v after %d asks", p, check.asked)
	}
	for name, env := range map[string]*tools.Env{"nil env": nil, "nil config": {Command: check.check}, "nil checker": {Config: cfg}} {
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: env, Args: map[string]any{"command": "ls"}}
		if p, ok := r.prepare(ctx, call); ok {
			t.Errorf("%s: prepared=%+v", name, p)
		}
	}

	// Isolated backends key decisions as isolated; unknown backends skip preparation.
	if err := cfg.Set(terminalconfig.Backend, "box"); err != nil {
		t.Fatal(err)
	}
	check = &asking{verdict: tools.Verdict{Policy: true}}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(ctx, call); !ok || p.Key != preparedKey("ls", "", true) || !check.isolated {
		t.Errorf("isolated backend gave %+v, ok=%v, isolated=%v", p, ok, check.isolated)
	}
	if err := cfg.Set(terminalconfig.Backend, "nowhere"); err != nil {
		t.Fatal(err)
	}
	check = &asking{verdict: tools.Verdict{Policy: true}}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(ctx, call); ok || check.asked != 0 {
		t.Errorf("missing backend gave %+v after %d asks", p, check.asked)
	}
}

// TestThePassAheadThroughTheApprovals verifies end-to-end prepared approval reuse and yolo-mode invalidation.
func TestThePassAheadThroughTheApprovals(t *testing.T) {
	r, cfg, checks := preparing(t)
	ctx := context.Background()
	cwd := t.TempDir()
	const command = "rm -rf build/"
	answers, answer := 0, approvals.Once
	env := &tools.Env{Config: cfg, Cwd: cwd}
	checks.Bind(env, approvals.Context{Session: "s", Config: cfg, Answer: func(string, string) string { answers++; return answer }})
	call := &tools.Call{Name: Terminal, SessionID: "s", Env: env, Args: map[string]any{"command": command}}

	p, ok := r.prepare(ctx, call)
	if !ok || !p.Verdict.User || p.Verdict.Refusal != nil || answers != 1 {
		t.Fatalf("prepare gave %+v, ok=%v after %d answers", p, ok, answers)
	}
	call.Prepared = &p
	refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, "")
	if refusal != "" || !strings.Contains(note, "approved by the user") || answers != 1 {
		t.Fatalf("approve after prepare gave %q / %q after %d answers", refusal, note, answers)
	}
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, ""); refusal != "" || answers != 2 {
		t.Fatalf("second approve gave %q after %d answers", refusal, answers)
	}

	checks.SetYolo("s", true)
	p, ok = r.prepare(ctx, call)
	if !ok || !p.Verdict.Policy || answers != 2 {
		t.Fatalf("prepare under yolo gave %+v, ok=%v after %d answers", p, ok, answers)
	}
	checks.SetYolo("s", false)
	answer = approvals.Deny
	call.Prepared = &p
	refusal, _ = r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd, "")
	if got := refusalOf(t, refusal); !strings.Contains(got.Error, "denied by user") || got.Status != "blocked" || answers != 3 {
		t.Fatalf("approve after disabling yolo gave %+v after %d answers", got, answers)
	}
}

// exposedEnv is a minimal sandbox Environment with configurable read-write host bind mounts for guard tests.
type exposedEnv struct {
	cwd       string
	mounts    []terminal.Mount
	home      string
	temp      string
	headCalls int
}

func (e *exposedEnv) Execute(_ context.Context, _ string, _ terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{Code: 1}, nil
}
func (e *exposedEnv) Head(_ context.Context, p, _ string, _ int) (string, bool) {
	e.headCalls++
	box := &terminal.Exposure{Mounts: e.mounts, Home: e.home, Temp: e.temp}
	if host := box.Host(box.Resolved(p)); host != "" {
		text, ok, _ := approvals.ReadHostScript("", host)
		return text, ok
	}
	return "", false
}
func (e *exposedEnv) Cleanup(bool) error                                   { return nil }
func (e *exposedEnv) Backend() string                                      { return "docker-exposed" }
func (e *exposedEnv) Cwd() string                                          { return e.cwd }
func (e *exposedEnv) SetCwd(cwd string)                                    { e.cwd = cwd }
func (e *exposedEnv) TempDir() string                                      { return e.temp }
func (e *exposedEnv) SandboxHome() string                                  { return e.home }
func (e *exposedEnv) Persistent() bool                                     { return false }
func (e *exposedEnv) SessionScoped() bool                                  { return false }
func (e *exposedEnv) HostFiles() bool                                      { return false }
func (e *exposedEnv) FetchFile(context.Context, string, string, int) error { return os.ErrNotExist }
func (e *exposedEnv) FetchRealpath(context.Context, string) string         { return "" }
func (e *exposedEnv) HostMounts() []terminal.Mount                         { return e.mounts }
func (e *exposedEnv) Mount() (string, string) {
	if len(e.mounts) == 0 {
		return "", ""
	}
	return e.mounts[0].Host, e.mounts[0].Sandbox
}

// lockSkillFixture creates and locks ops/locked-skill under cfg's default profile and returns its directory.
func lockSkillFixture(t *testing.T, r *registrant, cfg *config.Config, cwd string) string {
	t.Helper()
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	scope := r.skills.Scope(cfg, cwd)
	dir := filepath.Join(scope.Dir(), "ops", "locked-skill")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: locked-skill\ndescription: x\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := scope.SetLocked(context.Background(), "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scope.SetLocked(context.Background(), "locked-skill", false) })
	return dir
}

// TestSandboxGuardsUseExposureWithoutTextReplacement verifies T113 end-to-end through r.guards, r.typedLock, and lockScript.
func TestSandboxGuardsUseExposureWithoutTextReplacement(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	workspace := t.TempDir()
	lockSkillFixture(t, r, cfg, workspace)
	scope := r.skills.Scope(cfg, workspace)

	env := &exposedEnv{
		cwd:  "/workspace",
		home: "/root",
		temp: "/tmp",
		mounts: []terminal.Mount{
			{Host: workspace, Sandbox: "/workspace"},
			{Host: scope.Dir(), Sandbox: "/skills"},
		},
	}
	r.host.Register(places{{
		Name:      "docker-exposed",
		Title:     "Exposed",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Exposed:   func(*config.Config) bool { return true },
		Create:    func(context.Context, *terminal.Spec) (terminal.Environment, error) { return env, nil },
	}})
	if err := cfg.Set(terminalconfig.Backend, "docker-exposed"); err != nil {
		t.Fatal(err)
	}
	lease, err := r.host.Acquire(ctx, cfg, "s", workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: workspace}}

	for _, cmd := range []string{
		"echo x > /skills/ops/locked-skill/SKILL.md",
		"cd /; rm -rf skills/ops/locked-skill",
		`D=/skills/ops; rm -rf "$D/locked-skill"`,
		"rm -rf /",
	} {
		got := refusalOf(t, r.guards(ctx, call, lease, request{command: cmd}, cmd, nil))
		if got.Status != "blocked" {
			t.Errorf("guards(%q) = %+v, want blocked", cmd, got)
		}
	}

	for _, cmd := range []string{
		"echo x > /data/workspace/x",
		"echo x > /data/skills/ops/locked-skill/SKILL.md",
		"cat /skills/ops/locked-skill/SKILL.md",
	} {
		if got := r.guards(ctx, call, lease, request{command: cmd}, cmd, nil); got != "" {
			t.Errorf("guards(%q) unexpectedly blocked: %s", cmd, got)
		}
	}

	// Verify cwd outside every mount does not treat sandbox paths as host paths, while cd into a mount is still blocked.
	env.SetCwd("/unmounted")
	if got := r.guards(ctx, call, lease, request{command: "rm -rf /tmp/scratch", workdir: "/unmounted"}, "rm -rf /tmp/scratch", nil); got != "" {
		t.Errorf("guards(unmounted scratch delete) unexpectedly blocked: %s", got)
	}
	if got := refusalOf(t, r.guards(ctx, call, lease, request{command: "cd /skills/ops/locked-skill && echo x > SKILL.md", workdir: "/unmounted"},
		"cd /skills/ops/locked-skill && echo x > SKILL.md", nil)); got.Status != "blocked" {
		t.Errorf("guards(cd from unmounted into mount) = %+v, want blocked", got)
	}

	// Verify lockScript maps mounted sandbox paths through Exposure to ReadHostScript without calling the backend, and falls back to the
	// backend for unmounted sandbox paths.
	scriptPath := filepath.Join(workspace, "edit.sh")
	if err := os.WriteFile(scriptPath, []byte("echo x > /skills/ops/locked-skill/SKILL.md\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.SetCwd("/workspace")
	env.headCalls = 0
	read := lockScript(ctx, lease, lease.Exposure(), "/workspace", false)
	if text, ok := read("/workspace/edit.sh"); !ok || !strings.Contains(text, "locked-skill") || env.headCalls != 0 {
		t.Errorf("lockScript(mounted) = (%q, %v) after %d backend reads, want script content with 0 backend reads", text, ok, env.headCalls)
	}
	_, _ = read("/unmounted/sandbox-only.sh")
	if env.headCalls != 1 {
		t.Errorf("lockScript(unmounted) made %d backend reads, want 1", env.headCalls)
	}
	if got := refusalOf(t, r.guards(ctx, call, lease, request{command: "sh /workspace/edit.sh", workdir: "/workspace"},
		"sh /workspace/edit.sh", nil)); got.Status != "blocked" || !strings.Contains(got.Error, "locked-skill") {
		t.Errorf("guards(sh /workspace/edit.sh) = %+v, want blocked for locked-skill", got)
	}

	// Verify typedLock uses Exposure for the held sandbox session.
	checkTyped := r.typedLock(ctx, cfg, "s", workspace, "/workspace", nil)
	if checkTyped == nil {
		t.Fatal("typedLock returned nil with a locked skill")
	}
	if got := checkTyped("echo x > /skills/ops/locked-skill/SKILL.md"); got == "" {
		t.Error("typedLock allowed write into mounted locked skill")
	}
	if got := checkTyped("echo x > /data/workspace/x"); got != "" {
		t.Errorf("typedLock unexpectedly refused unrelated sandbox path: %s", got)
	}
}

// TestGuardsHonorCarriedAliasesAndFunctionsInSkillLock verifies T419 through r.guards and r.typedLock.
func TestGuardsHonorCarriedAliasesAndFunctionsInSkillLock(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	cwd := t.TempDir()
	locked := filepath.ToSlash(lockSkillFixture(t, r, cfg, cwd))

	env := &exposedEnv{cwd: cwd, home: cwd, temp: cwd}
	r.host.Register(places{{
		Name:   "here-test",
		Title:  "HereTest",
		Create: func(context.Context, *terminal.Spec) (terminal.Environment, error) { return env, nil },
	}})
	if err := cfg.Set(terminalconfig.Backend, "here-test"); err != nil {
		t.Fatal(err)
	}
	lease, err := r.host.Acquire(ctx, cfg, "s", cwd)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd}}
	carried := lex.ReadCarried("alias g='cd'\ngo () {\n  cd \"$1\"\n}\n")

	for _, cmd := range []string{
		"g " + locked + " && echo x > SKILL.md",
		"go " + locked + " && echo x > SKILL.md",
	} {
		got := refusalOf(t, r.guards(ctx, call, lease, request{command: cmd}, cmd, carried))
		if got.Status != "blocked" || !strings.Contains(got.Error, "locked-skill") {
			t.Errorf("guards(%q) with carried alias/func = %+v, want blocked for locked-skill", cmd, got)
		}
	}

	startup := filepath.Join(cwd, "startup.sh")
	if err := os.WriteFile(startup, []byte("rm -rf "+locked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bashEnv := lex.ReadCarried("declare -x BASH_ENV=" + strs.Quote(startup) + "\n")
	if got := refusalOf(t, r.guards(ctx, call, lease, request{command: "bash -c 'echo hi'"}, "bash -c 'echo hi'", bashEnv)); got.Status != "blocked" || !strings.Contains(got.Error, "locked-skill") {
		t.Errorf("guards(bash -c with carried BASH_ENV) = %+v, want blocked for locked-skill", got)
	}

	checkTyped := r.typedLock(ctx, cfg, "s", cwd, cwd, carried)
	if checkTyped == nil {
		t.Fatal("typedLock returned nil with a locked skill")
	}
	if got := checkTyped("go " + locked + " && echo x > SKILL.md"); got == "" {
		t.Error("typedLock allowed carried function writing locked skill")
	}
	if got := checkTyped("ls"); got != "" {
		t.Errorf("typedLock unexpectedly refused ls: %s", got)
	}
}
