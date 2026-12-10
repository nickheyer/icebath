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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What every refusal of an act on the running program names
const ownProgram = "this runtime's own icebath"

// The program the floor guards as the one running: the test's own binary, its folder and its name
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

// This machine as the place a background job runs, its script run by /bin/sh
type shellHere struct{ terminal.Environment }

func (shellHere) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	return terminal.Command{Argv: []string{"/bin/sh", "-c", script}, Dir: dir, Env: os.Environ()}, nil
}

// One text sent to a background shell after the text sent to it before, from the folder it started in
type stdinCase struct {
	name, sent, data, cwd string
}

// The floor refuses the text as an act on the running program
func floorRefuses(t *testing.T, r *registrant, cfg *config.Config, c stdinCase) {
	t.Helper()
	got := refusalOf(t, r.stdinRefusal(context.Background(), cfg, c.sent, c.data, c.cwd))
	if got.Status != "blocked" || !strings.Contains(got.Error, ownProgram) {
		t.Errorf("%s: %q after %q in %q gives %+v, want it blocked as an act on the running program", c.name, c.data, c.sent, c.cwd, got)
	}
}

// The floor lets the text go
func floorLets(t *testing.T, r *registrant, cfg *config.Config, c stdinCase) {
	t.Helper()
	if got := r.stdinRefusal(context.Background(), cfg, c.sent, c.data, c.cwd); got != "" {
		t.Errorf("%s: %q after %q in %q is refused: %s", c.name, c.data, c.sent, c.cwd, got)
	}
}

// A text that deletes or stops the running program is refused sent whole, split over several writes, after a cd that makes a relative
// name reach it, and after line editing that leaves it on the line; a line the editing killed, and every harmless text, goes
func TestTextSentToABackgroundShellMeetsTheFloor(t *testing.T) {
	r, cfg, _ := preparing(t)
	exe, dir, name := runningProgram(t)
	q := strs.Quote(exe)
	whole := "rm -f " + q + "\r"
	half := len("rm -f ") + len(q)/2
	for _, c := range []stdinCase{
		{name: "the delete sent whole", data: whole},
		{name: "the delete written without Enter", data: "rm -f " + q},
		{name: "the delete split after its verb", sent: "rm -f ", data: q + "\r"},
		{name: "the delete split inside its path", sent: whole[:half], data: whole[half:]},
		{name: "a relative name after a cd sent before", sent: "cd " + strs.Quote(dir) + "\r", data: "rm -f " + strs.Quote(name) + "\r"},
		{name: "a relative name from the folder the process started in", data: "rm -f " + strs.Quote(name) + "\r", cwd: dir},
		{name: "a cd and the delete in one text", data: "cd " + strs.Quote(dir) + " && rm -f " + strs.Quote(name) + "\r"},
		{name: "characters erased by backspace", data: "rm -f " + q + "XY\b\b\r"},
		{name: "a character erased by delete", data: "rm -f " + q + "X\x7f\r"},
		{name: "an erase in a later write", sent: "rm -f " + q + "X", data: "\x7f\r"},
		{name: "a word erased", data: "rm -f /tmp/elsewhere\x17" + q + "\r"},
		{name: "the delete typed after a killed line", data: "echo safe\x15rm -f " + q + "\r"},
		{name: "the delete typed after an interrupt", data: "echo safe\x03rm -f " + q + "\r"},
		{name: "a kill of the parent", data: "kill $PPID\r"},
		{name: "a kill of the program's pid", data: "kill " + strconv.Itoa(os.Getpid()) + "\r"},
	} {
		floorRefuses(t, r, cfg, c)
	}
	other := filepath.Join(t.TempDir(), "notes.txt")
	elsewhere := t.TempDir()
	for _, c := range []stdinCase{
		{name: "an answer to a prompt", data: "y\r"},
		{name: "a password", data: "hunter2\r"},
		{name: "a listing", data: "ls -la\r"},
		{name: "Enter alone", data: "\r"},
		{name: "a delete of another file", data: "rm -f " + strs.Quote(other) + "\r"},
		{name: "a delete of another file after a harmless line", sent: "ls\r", data: "rm -f " + strs.Quote(other) + "\r"},
		{name: "the first half of a delete", data: "rm -f "},
		{name: "the program's path with a suffix", data: "rm -f " + q + "_zap\r"},
		{name: "a line killed before Enter", data: "rm -f " + q + "\x15echo safe\r"},
		{name: "a line interrupted before Enter", data: "rm -f " + q + "\x03echo safe\r"},
		{name: "a relative name after a cd elsewhere", sent: "cd " + strs.Quote(elsewhere) + "\r", data: "rm -f " + strs.Quote(name) + "\r", cwd: dir},
	} {
		floorLets(t, r, cfg, c)
	}
}

// A text sent to a background process through the tool reaches it only when the floor lets it: a refused write or submit answers with
// the refusal and puts nothing on the process's stdin, and a harmless one is written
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
				t.Fatalf("%s of %q gives %+v", action, data, got)
			}
		}
	}
	var sent terminal.Report
	if err := json.Unmarshal([]byte(call("submit", "harmless line")), &sent); err != nil || sent.Status != "ok" {
		t.Fatalf("the harmless submit gives %+v (%v)", sent, err)
	}
	call("close", "")
	if done := r.host.Jobs.Wait(ctx, cfg, "s", j.ID, ptr(60), nil); done.Status != "exited" {
		t.Fatalf("cat did not end at the end of its input: %+v", done)
	}
	log := r.host.Jobs.Log(cfg, "s", j.ID, nil, 1000)
	if log.Output == nil || !strings.Contains(*log.Output, "harmless line") {
		t.Fatalf("the harmless line never reached the process: %+v", log)
	}
	if strings.Contains(*log.Output, "rm -f") || strings.Contains(*log.Output, "PPID") {
		t.Fatalf("a refused text reached the process: %q", *log.Output)
	}
}

// Line editing that moves the cursor or recalls an earlier line is read as the interactive shell reads it: a program path typed first
// with the delete put before it by Ctrl-A, Home, the left arrow or Ctrl-B, and an earlier harmless line recalled by the up arrow, Ctrl-P,
// a history expansion, a quick substitution or fc and then cut down to the program, all delete the program
func TestCursorMovesAndHistoryRecallAreReadAsTheShellReadsThem(t *testing.T) {
	r, cfg, _ := preparing(t)
	exe, _, _ := runningProgram(t)
	q := strs.Quote(exe)
	back := utf8.RuneCountInString(q)
	earlier := "rm -f " + q + "_zap\r"
	floorLets(t, r, cfg, stdinCase{name: "the earlier line alone", data: earlier})
	erase := strings.Repeat("\x7f", len("_zap"))
	for _, c := range []stdinCase{
		{name: "Ctrl-A to the start of the line", data: q + "\x01rm -f \r"},
		{name: "Home to the start of the line", data: q + "\x1b[Hrm -f \r"},
		{name: "left arrows to the start of the line", data: q + strings.Repeat("\x1b[D", back) + "rm -f \r"},
		{name: "Ctrl-B to the start of the line", data: q + strings.Repeat("\x02", back) + "rm -f \r"},
		{name: "the up arrow and erases", sent: earlier, data: "\x1b[A" + erase + "\r"},
		{name: "Ctrl-P and erases", sent: earlier, data: "\x10" + erase + "\r"},
		{name: "a history expansion", sent: earlier, data: "!!:s/_zap//\r"},
		{name: "a quick substitution", sent: earlier, data: "^_zap^\r"},
		{name: "fc with a substitution", sent: earlier, data: "fc -s _zap=\r"},
	} {
		floorRefuses(t, r, cfg, c)
	}
}
