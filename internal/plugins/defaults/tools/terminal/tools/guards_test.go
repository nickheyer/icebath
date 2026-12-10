package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// The terminal tools over a host of the test's own, with the approvals of the profile, the default profile in use and no sudo password
func preparing(t *testing.T) (*registrant, *config.Config, *approvals.Approvals) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("SUDO_PASSWORD", "")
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
	// The place the settings name by default, on this machine, and a sandbox
	host.Register(places{{Name: cfg.GetString(terminalconfig.Backend), Title: "Here"}, {Name: "box", Title: "Box", Isolated: true}})
	return &registrant{host: host, config: cfg, approvals: checks, tools: &tools.Registry{}, hooks: points}, cfg, checks
}

// Places commands run in, as a terminal plugin offers them
type places []terminal.Backend

func (p places) Backends() []terminal.Backend { return p }

// A check of commands that counts how often it is asked and gives the verdict
type asking struct {
	asked   int
	verdict tools.Verdict
	// Command, folder and isolation of the last ask
	command, cwd string
	isolated     bool
	// Runs inside each ask, such as a cancel of the context
	during func()
}

func (a *asking) check(_ context.Context, command, cwd string, isolated bool) tools.Verdict {
	a.asked++
	a.command, a.cwd, a.isolated = command, cwd, isolated
	if a.during != nil {
		a.during()
	}
	return a.verdict
}

// A terminal call of the session whose commands the check judges, with the decision made ahead for it
func preparedCall(cfg *config.Config, check *asking, p *tools.Prepared) *tools.Call {
	return &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Command: check.check}, Prepared: p}
}

// What the model reads of a refusal, empty when the command may run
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
		t.Fatalf("the refusal is no JSON: %s", text)
	}
	return out
}

// A check that refuses every command it is asked about, so a call that asks shows it
func refusing() *asking {
	return &asking{verdict: tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: asked again.", Outcome: "denied"}}}
}

// A decision made ahead is used for the identical command, folder and isolation alone, and only once: the second look at the same call,
// and any call whose command, workdir or isolation differs, asks again, and the decision is spent either way
func TestADecisionMadeAheadIsUsedOnceForTheSameCommand(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	cwd := t.TempDir()
	const command = "rm -rf build/"
	yes := tools.Verdict{User: true, Note: "Command required approval (recursive delete) and was approved by the user."}

	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: yes})
	refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd)
	if refusal != "" || note != yes.Note || check.asked != 0 || call.Prepared != nil {
		t.Fatalf("the decision made ahead gives %q and %q after %d asks, the call keeps %+v", refusal, note, check.asked, call.Prepared)
	}
	refusal, note = r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd)
	if got := refusalOf(t, refusal); got.Error != "BLOCKED: asked again." || got.Status != "blocked" || note != "" || check.asked != 1 {
		t.Fatalf("the second look gives %+v and %q after %d asks", got, note, check.asked)
	}

	cases := []struct {
		name     string
		key      string
		req      request
		command  string
		isolated bool
	}{
		{"another command", preparedKey(command, "", false), request{command: "rm -rf build"}, "rm -rf build", false},
		{"the command with a space more", preparedKey(command, "", false), request{command: command + " "}, command + " ", false},
		{"another workdir", preparedKey(command, "", false), request{command: command, workdir: "sub"}, command, false},
		{"no workdir where one was decided", preparedKey(command, "sub", false), request{command: command}, command, false},
		{"an isolated backend where a local one was decided", preparedKey(command, "", false), request{command: command}, command, true},
		{"a local backend where an isolated one was decided", preparedKey(command, "", true), request{command: command}, command, false},
	}
	for _, c := range cases {
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: c.key, Verdict: yes})
		refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: c.isolated}}, c.req, c.command, cwd)
		if refusalOf(t, refusal).Error != "BLOCKED: asked again." || check.asked != 1 || call.Prepared != nil {
			t.Errorf("for %s the decision made ahead was used (%d asks), or kept: %+v", c.name, check.asked, call.Prepared)
		}
		if check.command != c.command || check.cwd != cwd || check.isolated != c.isolated {
			t.Errorf("for %s the check was asked of %q in %q, isolated %v", c.name, check.command, check.cwd, check.isolated)
		}
	}
	// The same workdir and isolation as decided use it
	check = refusing()
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "sub", true), Verdict: yes})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: command, workdir: "sub"}, command,
		cwd); refusal != "" || check.asked != 0 {
		t.Fatalf("the decision made ahead for the workdir on an isolated backend was not used: %s", refusal)
	}
}

// A yes that came of the policy in force, with nobody asked, is never used: the policy in force as the command runs decides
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
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir())
		if refusalOf(t, refusal).Error != "BLOCKED: asked again." || note != "" || check.asked != 1 || call.Prepared != nil {
			t.Errorf("the policy's yes %+v was used: %q after %d asks", yes, refusal, check.asked)
		}
	}
}

// The reviewer's yes holds only while the mode is still smart: switched to asking or to Never, the mode in force decides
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
			t.Fatalf("the mode reads %q after it was set to %q", approvals.Mode(cfg), mode.value)
		}
		check := refusing()
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: yes})
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir())
		if used := refusal == "" && note == yes.Note && check.asked == 0; used != mode.used {
			t.Errorf("with the mode %s the reviewer's yes was used: %v (%q after %d asks)", mode.value, used, refusal, check.asked)
		}
	}
}

// A refusal decided ahead stands without asking again, unless a rule that reads the folder and the settings as the command runs made it:
// that one is judged again where the command really starts
func TestARefusalMadeAheadStandsUnlessAFloorMadeIt(t *testing.T) {
	r, cfg, _ := preparing(t)
	ctx := context.Background()
	const command = "rm -rf build/"
	for _, outcome := range []string{"denied", "timeout", "cancelled", "blocked", "notify_failed", "unrecognized_answer"} {
		check := &asking{verdict: tools.Verdict{Policy: true}}
		no := tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: refused ahead (" + outcome + ").", Outcome: outcome}}
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: no})
		refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, t.TempDir())
		if got := refusalOf(t, refusal); got.Error != no.Refusal.Message || check.asked != 0 {
			t.Errorf("the refusal made ahead as %s gives %+v after %d asks", outcome, got, check.asked)
		}
	}
	for _, outcome := range []string{"hardline", "user_deny"} {
		check := &asking{verdict: tools.Verdict{Policy: true}}
		no := tools.Verdict{Refusal: &tools.Refusal{Message: "BLOCKED: a floor ahead.", Outcome: outcome}}
		call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(command, "", false), Verdict: no})
		cwd := t.TempDir()
		refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd)
		if refusal != "" || check.asked != 1 || check.cwd != cwd {
			t.Errorf("the %s refusal made ahead was not judged again in %s: %q after %d asks in %q", outcome, cwd, refusal, check.asked, check.cwd)
		}
	}
}

// Folder of the running program, and the command that deletes it read from the folder above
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

// The rules no answer lets through read the command again in the folder it really starts in and the settings in force: a yes made ahead
// where the command deleted nothing is refused where it deletes the program, and an always-deny rule added since refuses it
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
		refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: deletion}, deletion, parent)
		got := refusalOf(t, refusal)
		if !strings.HasPrefix(got.Error, "BLOCKED (hardline): ") || !strings.Contains(got.Error, "own icebath binary") || got.Status != "blocked" ||
			note != "" || check.asked != 0 {
			t.Errorf("the yes %+v made ahead gives %+v in the program's folder after %d asks", yes, got, check.asked)
		}
		call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(deletion, "", false), Verdict: yes})
		if refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: deletion}, deletion, t.TempDir()); refusal != "" ||
			note != yes.Note {
			t.Errorf("the yes %+v made ahead was not used where the command deletes nothing: %s", yes, refusal)
		}
	}

	// An always-deny rule the user added after the decision was made ahead
	const push = "git push --force origin main"
	if err := cfg.Set(approvalsconfig.Deny, []any{"git push --force*"}); err != nil {
		t.Fatal(err)
	}
	if v := checks.Preconfirmed(ctx, approvals.Context{Config: cfg}, push, "", false); v.Refusal == nil || v.Refusal.Outcome != "user_deny" {
		t.Fatalf("the deny rule does not refuse the push: %+v", v)
	}
	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(push, "", false), Verdict: tools.Verdict{User: true}})
	refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: push}, push, t.TempDir())
	if got := refusalOf(t, refusal); !strings.Contains(got.Error, "'git push --force*'") || check.asked != 0 {
		t.Fatalf("a yes made ahead of a deny rule gives %+v after %d asks", got, check.asked)
	}
	// On an isolated backend the program's folder is out of reach, and the deny rule still refuses
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(deletion, "", true), Verdict: tools.Verdict{User: true, Note: "isolated"}})
	if refusal, note := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: deletion}, deletion,
		parent); refusal != "" || note != "isolated" {
		t.Fatalf("the yes made ahead on an isolated backend gives %s", refusal)
	}
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(push, "", true), Verdict: tools.Verdict{User: true}})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{Backend: terminal.Backend{Isolated: true}}, request{command: push}, push,
		parent); !strings.Contains(refusalOf(t, refusal).Error, "'git push --force*'") {
		t.Fatalf("a yes made ahead on an isolated backend runs a command a deny rule names: %s", refusal)
	}
}

// A command too long or complex to read to the end runs on a person's yes made ahead, never on the reviewer's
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
		t.Fatal("no padding ran the scanners out of budget")
	}
	if err := cfg.Set(approvalsconfig.Mode, approvalsconfig.Smart); err != nil {
		t.Fatal(err)
	}
	check := refusing()
	call := preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(unread, "", false), Verdict: tools.Verdict{User: true, Note: "approved"}})
	if refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: unread}, unread, t.TempDir()); refusal != "" || note != "approved" ||
		check.asked != 0 {
		t.Fatalf("a person's yes made ahead for the unread command gives %q after %d asks", refusal, check.asked)
	}
	call = preparedCall(cfg, check, &tools.Prepared{Key: preparedKey(unread, "", false), Verdict: tools.Verdict{Smart: true, Note: "approved"}})
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: unread}, unread, t.TempDir()); refusalOf(t, refusal).Error !=
		"BLOCKED: asked again." || check.asked != 1 {
		t.Fatalf("the reviewer's yes made ahead for the unread command gives %q after %d asks", refusal, check.asked)
	}
}

// Without an approval system nothing runs, a decision made ahead included
func TestNoApprovalSystemRunsNothing(t *testing.T) {
	r, cfg, _ := preparing(t)
	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg},
		Prepared: &tools.Prepared{Key: preparedKey("ls", "", false), Verdict: tools.Verdict{User: true}}}
	refusal, _ := r.approve(context.Background(), call, &terminal.Lease{}, request{command: "ls"}, "ls", t.TempDir())
	if got := refusalOf(t, refusal); got.Error != "Command not run: no approval system can check it in this session." || got.Status != "blocked" {
		t.Fatalf("a call without an approval system gives %+v", got)
	}
}

// The pass ahead judges the command that will run, in the folder it would start in now, and keys the decision on what the call runs; a call
// refused before approval, a cancelled pass and a call without settings or an approval system are not prepared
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
		{"a plain command", map[string]any{"command": "rm -rf build/"}, "rm -rf build/", "", cwd},
		{"a relative workdir", map[string]any{"command": "ls", "workdir": "sub"}, "ls", "sub", filepath.Join(cwd, "sub")},
		{"an absolute workdir", map[string]any{"command": "ls", "workdir": "/srv/x"}, "ls", "/srv/x", "/srv/x"},
		{"a workdir in the home", map[string]any{"command": "ls", "workdir": "~/x"}, "ls", "~/x", "~/x"},
		{"a background command", map[string]any{"command": "sleep 5", "background": true}, "sleep 5", "", cwd},
		{"a foreground command ending in &", map[string]any{"command": "sleep 5 &"}, "sleep 5", "", cwd},
		{"a positive timeout", map[string]any{"command": "ls", "timeout": 30}, "ls", "", cwd},
	}
	for _, c := range cases {
		check := &asking{verdict: tools.Verdict{User: true, Note: "yes"}}
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: c.args}
		p, ok := r.prepare(ctx, call)
		if !ok || p.Key != preparedKey(c.command, c.workdir, false) || !p.Verdict.User || p.Verdict.Note != "yes" {
			t.Errorf("%s is prepared as %+v, %v", c.name, p, ok)
			continue
		}
		if check.asked != 1 || check.command != c.command || check.cwd != c.startsIn || check.isolated {
			t.Errorf("%s was judged %d times as %q in %q", c.name, check.asked, check.command, check.cwd)
		}
		if call.Prepared != nil {
			t.Errorf("%s was handed its decision by the pass itself", c.name)
		}
	}
	// Arguments given only as text are read
	check := &asking{verdict: tools.Verdict{User: true}}
	call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, RawArgs: `{"command":"ls -la"}`}
	if p, ok := r.prepare(ctx, call); !ok || p.Key != preparedKey("ls -la", "", false) {
		t.Errorf("a call with its arguments as text is prepared as %+v, %v", p, ok)
	}

	refusedBefore := []struct {
		name string
		args map[string]any
		raw  string
	}{
		{"no command", map[string]any{}, ""},
		{"code in place of a command", map[string]any{"code": "print(1)"}, ""},
		{"a command that is no text", map[string]any{"command": 5}, ""},
		{"a zero timeout", map[string]any{"command": "ls", "timeout": 0}, ""},
		{"a negative timeout", map[string]any{"command": "ls", "timeout": -1}, ""},
		{"a workdir with a separator", map[string]any{"command": "ls", "workdir": "a;b"}, ""},
		{"a workdir with a substitution", map[string]any{"command": "ls", "workdir": "$(id)"}, ""},
		{"a foreground notify", map[string]any{"command": "ls", "notify": true}, ""},
		{"a foreground pty", map[string]any{"command": "ls", "pty": true}, ""},
		{"a long-lived server in the foreground", map[string]any{"command": "npm run dev"}, ""},
		{"a background wrapper in the foreground", map[string]any{"command": "nohup ./serve"}, ""},
		{"an inline & in the foreground", map[string]any{"command": "sleep 5 & echo done"}, ""},
		{"arguments that are no JSON", nil, "{not json"},
	}
	for _, c := range refusedBefore {
		check := &asking{verdict: tools.Verdict{User: true}}
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: c.args, RawArgs: c.raw}
		if p, ok := r.prepare(ctx, call); ok || check.asked != 0 {
			t.Errorf("%s is prepared as %+v after %d asks", c.name, p, check.asked)
		}
	}

	// A pass cancelled while the check ran keeps nothing
	cancelled, cancel := context.WithCancel(ctx)
	check = &asking{verdict: tools.Verdict{User: true}, during: cancel}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(cancelled, call); ok || check.asked != 1 {
		t.Errorf("a cancelled pass is prepared as %+v after %d asks", p, check.asked)
	}
	for name, env := range map[string]*tools.Env{"no environment": nil, "no settings": {Command: check.check}, "no approval system": {Config: cfg}} {
		call := &tools.Call{Name: Terminal, SessionID: "s", Env: env, Args: map[string]any{"command": "ls"}}
		if p, ok := r.prepare(ctx, call); ok {
			t.Errorf("a call with %s is prepared as %+v", name, p)
		}
	}

	// On an isolated place the decision is made and keyed as isolated, and a place the settings name that does not exist prepares nothing
	if err := cfg.Set(terminalconfig.Backend, "box"); err != nil {
		t.Fatal(err)
	}
	check = &asking{verdict: tools.Verdict{Policy: true}}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(ctx, call); !ok || p.Key != preparedKey("ls", "", true) || !check.isolated {
		t.Errorf("a call on an isolated place is prepared as %+v, %v, judged isolated %v", p, ok, check.isolated)
	}
	if err := cfg.Set(terminalconfig.Backend, "nowhere"); err != nil {
		t.Fatal(err)
	}
	check = &asking{verdict: tools.Verdict{Policy: true}}
	call = &tools.Call{Name: Terminal, SessionID: "s", Env: &tools.Env{Config: cfg, Cwd: cwd, Command: check.check}, Args: map[string]any{"command": "ls"}}
	if p, ok := r.prepare(ctx, call); ok || check.asked != 0 {
		t.Errorf("a call on a place that does not exist is prepared as %+v after %d asks", p, check.asked)
	}
}

// Through the approvals of the profile: a person's answer given in the pass ahead runs the command without asking again, once; a yes of
// yolo given ahead does not survive yolo being turned off before the command runs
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
		t.Fatalf("the pass ahead gives %+v, %v after %d answers", p, ok, answers)
	}
	call.Prepared = &p
	refusal, note := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd)
	if refusal != "" || !strings.Contains(note, "approved by the user") || answers != 1 {
		t.Fatalf("the run after the pass gives %q and %q after %d answers", refusal, note, answers)
	}
	if refusal, _ := r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd); refusal != "" || answers != 2 {
		t.Fatalf("a second run of the call gives %q after %d answers", refusal, answers)
	}

	checks.SetYolo("s", true)
	p, ok = r.prepare(ctx, call)
	if !ok || !p.Verdict.Policy || answers != 2 {
		t.Fatalf("the pass ahead under yolo gives %+v, %v after %d answers", p, ok, answers)
	}
	checks.SetYolo("s", false)
	answer = approvals.Deny
	call.Prepared = &p
	refusal, _ = r.approve(ctx, call, &terminal.Lease{}, request{command: command}, command, cwd)
	if got := refusalOf(t, refusal); !strings.Contains(got.Error, "denied by user") || got.Status != "blocked" || answers != 3 {
		t.Fatalf("the run after yolo was turned off gives %+v after %d answers", got, answers)
	}
}
