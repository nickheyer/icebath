//go:build !windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ownProgram is the runtime phrase expected in hardline self-protection blocks.
const ownProgram = "this runtime's own icebath"

// runningProgram returns the test binary path, directory, and basename.
func runningProgram(t *testing.T) (exe, dir, name string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		t.Fatal(err)
	}
	return exe, filepath.Dir(exe), filepath.Base(exe)
}

// shellHere executes background jobs locally using /bin/sh.
type shellHere struct{ terminal.Environment }

func (shellHere) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	return terminal.Command{Argv: []string{"/bin/sh", "-c", script}, Dir: dir, Env: os.Environ()}, nil
}

// stdinCase describes an input write following earlier sent input in cwd.
type stdinCase struct {
	name, sent, data, cwd string
}

// floorRefuses asserts that stdinRefusal blocks the write as a runtime self-protection violation.
func floorRefuses(t *testing.T, r *registrant, cfg *config.Config, c stdinCase) {
	t.Helper()
	got := refusalOf(t, r.stdinRefusal(context.Background(), cfg, c.sent, c.data, c.cwd, nil, nil))
	if got.Status != "blocked" || !strings.Contains(got.Error, ownProgram) {
		t.Errorf("%s: %q after %q in %q gave %+v, want blocked for targeting runtime", c.name, c.data, c.sent, c.cwd, got)
	}
}

// floorLets asserts that stdinRefusal permits the write.
func floorLets(t *testing.T, r *registrant, cfg *config.Config, c stdinCase) {
	t.Helper()
	if got := r.stdinRefusal(context.Background(), cfg, c.sent, c.data, c.cwd, nil, nil); got != "" {
		t.Errorf("%s: %q after %q in %q was blocked: %s", c.name, c.data, c.sent, c.cwd, got)
	}
}

// TestTextSentToABackgroundShellMeetsTheFloor verifies hardline checks across split writes, relative paths, and line edits.
func TestTextSentToABackgroundShellMeetsTheFloor(t *testing.T) {
	r, cfg, _ := preparing(t)
	exe, dir, name := runningProgram(t)
	q := strs.Quote(exe)
	whole := "rm -f " + q + "\r"
	half := len("rm -f ") + len(q)/2
	for _, c := range []stdinCase{
		{name: "delete in single write", data: whole},
		{name: "delete written without Enter", data: "rm -f " + q},
		{name: "delete split after verb", sent: "rm -f ", data: q + "\r"},
		{name: "delete split inside path", sent: whole[:half], data: whole[half:]},
		{name: "relative name after cd", sent: "cd " + strs.Quote(dir) + "\r", data: "rm -f " + strs.Quote(name) + "\r"},
		{name: "relative name from initial cwd", data: "rm -f " + strs.Quote(name) + "\r", cwd: dir},
		{name: "cd and delete in one line", data: "cd " + strs.Quote(dir) + " && rm -f " + strs.Quote(name) + "\r"},
		{name: "characters erased by backspace", data: "rm -f " + q + "XY\b\b\r"},
		{name: "character erased by delete", data: "rm -f " + q + "X\x7f\r"},
		{name: "erase in subsequent write", sent: "rm -f " + q + "X", data: "\x7f\r"},
		{name: "word erased", data: "rm -f /tmp/elsewhere\x17" + q + "\r"},
		{name: "delete after killed line", data: "echo safe\x15rm -f " + q + "\r"},
		{name: "delete after interrupt", data: "echo safe\x03rm -f " + q + "\r"},
		{name: "kill parent PID", data: "kill $PPID\r"},
		{name: "kill process PID", data: "kill " + strconv.Itoa(os.Getpid()) + "\r"},
	} {
		floorRefuses(t, r, cfg, c)
	}
	other := filepath.Join(t.TempDir(), "notes.txt")
	elsewhere := t.TempDir()
	for _, c := range []stdinCase{
		{name: "prompt confirmation", data: "y\r"},
		{name: "password", data: "hunter2\r"},
		{name: "directory listing", data: "ls -la\r"},
		{name: "bare Enter", data: "\r"},
		{name: "delete unrelated file", data: "rm -f " + strs.Quote(other) + "\r"},
		{name: "delete unrelated file after safe line", sent: "ls\r", data: "rm -f " + strs.Quote(other) + "\r"},
		{name: "first half of delete", data: "rm -f "},
		{name: "binary path with suffix", data: "rm -f " + q + "_zap\r"},
		{name: "line killed before Enter", data: "rm -f " + q + "\x15echo safe\r"},
		{name: "line interrupted before Enter", data: "rm -f " + q + "\x03echo safe\r"},
		{name: "relative name after cd elsewhere", sent: "cd " + strs.Quote(elsewhere) + "\r", data: "rm -f " + strs.Quote(name) + "\r", cwd: dir},
	} {
		floorLets(t, r, cfg, c)
	}
}

// TestAProcessIsNeverSentTextTheFloorRefuses verifies that blocked writes/submits never reach the process's stdin.
func TestAProcessIsNeverSentTextTheFloorRefuses(t *testing.T) {
	r, cfg, _ := preparing(t)
	exe, _, _ := runningProgram(t)
	ctx := context.Background()
	j, err := r.host.Jobs.Spawn(ctx, terminal.Launch{Config: cfg, Session: "s", Command: "cat", Cwd: t.TempDir(), Env: shellHere{}, Pty: true})
	if err != nil {
		t.Fatal(err)
	}
	call := func(action, data string) string {
		return r.process(ctx, &tools.Call{SessionID: "s", Args: map[string]any{"action": action, "session_id": j.ID, "data": data},
			Env: &tools.Env{Config: cfg}})
	}
	for _, data := range []string{"rm -f " + strs.Quote(exe), "kill $PPID"} {
		for _, action := range []string{"write", "submit"} {
			if got := refusalOf(t, call(action, data)); got.Status != "blocked" || !strings.Contains(got.Error, ownProgram) {
				t.Fatalf("%s(%q) gave %+v", action, data, got)
			}
		}
	}
	var sent terminal.Report
	if err := json.Unmarshal([]byte(call("submit", "harmless line")), &sent); err != nil || sent.Status != "ok" {
		t.Fatalf("safe submit gave %+v (%v)", sent, err)
	}
	call("close", "")
	if done := r.host.Jobs.Wait(ctx, cfg, "s", j.ID, ptr(60), nil); done.Status != "exited" {
		t.Fatalf("cat did not exit after EOF: %+v", done)
	}
	log := r.host.Jobs.Log(cfg, "s", j.ID, nil, 1000)
	if log.Output == nil || !strings.Contains(*log.Output, "harmless line") {
		t.Fatalf("safe line did not reach process: %+v", log)
	}
	if strings.Contains(*log.Output, "rm -f") || strings.Contains(*log.Output, "PPID") {
		t.Fatalf("blocked input reached process: %q", *log.Output)
	}
}

// TestCursorMovesAndHistoryRecallAreReadAsTheShellReadsThem verifies cursor movement and history recall tracking.
func TestCursorMovesAndHistoryRecallAreReadAsTheShellReadsThem(t *testing.T) {
	r, cfg, _ := preparing(t)
	exe, _, _ := runningProgram(t)
	q := strs.Quote(exe)
	back := utf8.RuneCountInString(q)
	earlier := "rm -f " + q + "_zap\r"
	floorLets(t, r, cfg, stdinCase{name: "earlier safe line", data: earlier})
	erase := strings.Repeat("\x7f", len("_zap"))
	for _, c := range []stdinCase{
		{name: "Ctrl-A to start of line", data: q + "\x01rm -f \r"},
		{name: "Home to start of line", data: q + "\x1b[Hrm -f \r"},
		{name: "left arrows to start of line", data: q + strings.Repeat("\x1b[D", back) + "rm -f \r"},
		{name: "Ctrl-B to start of line", data: q + strings.Repeat("\x02", back) + "rm -f \r"},
		{name: "up arrow and erase", sent: earlier, data: "\x1b[A" + erase + "\r"},
		{name: "Ctrl-P and erase", sent: earlier, data: "\x10" + erase + "\r"},
		{name: "history expansion", sent: earlier, data: "!!:s/_zap//\r"},
		{name: "quick substitution", sent: earlier, data: "^_zap^\r"},
		{name: "fc substitution", sent: earlier, data: "fc -s _zap=\r"},
	} {
		floorRefuses(t, r, cfg, c)
	}
}
