package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// places offers a fixed list of command backends.
type places []terminal.Backend

func (p places) Backends() []terminal.Backend { return p }

// programs offers a tool that runs the command it is given in the folder it names, as a terminal does, and a tool that runs code in
// the session's folder.
type programs struct{}

func (programs) Tools() []tools.Def {
	return []tools.Def{
		{Name: "command", Runs: tools.RunsCommands, Shell: func(call *tools.Call) (string, string, bool) {
			text, _ := call.Args["command"].(string)
			workdir, _ := call.Args["workdir"].(string)
			return text, workdir, true
		}},
		{Name: "script", Runs: tools.RunsCode, Shell: func(call *tools.Call) (string, string, bool) {
			code, _ := call.Args["code"].(string)
			return code, "", true
		}},
	}
}

// rig is a tool registry with checkpoint tracking hooked in, the settings it reads, its checkpoint store and a project folder.
type rig struct {
	registry *tools.Registry
	host     *terminal.Terminal
	cfg      *config.Config
	store    *checkpoints.Store
	wd       string
	// Called when a session is over, as the sessions host does on release.
	forget func(session string)
}

// rigged builds a rig whose commands run on a backend on this computer, with checkpoints on.
func rigged(t *testing.T) *rig {
	t.Helper()
	if !git.Installed(proc.Machine()) {
		t.Fatal("Checkpoint tests need git on the PATH.")
	}
	t.Setenv("ICEBATH_CHECKPOINT_TIMEOUT", "")
	t.Setenv("ICEBATH_CHECKPOINTS", "")
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	checkpointsconfig.Register(cfg)
	host := terminal.New(cfg, hooks.New(cfg))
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
	if err := cfg.Set(checkpointsconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	host.Register(places{{Name: cfg.GetString(terminalconfig.Backend), Title: "Here"}})
	registry := &tools.Registry{}
	registry.Register(programs{})
	forget := Register(registry, host)
	wd := filepath.Join(fsx.Written(t.TempDir()), "project")
	put(t, filepath.Join(wd, "go.mod"), "module example.com/project\n")
	return &rig{registry: registry, host: host, cfg: cfg, store: checkpoints.Open(cfg), wd: wd, forget: forget}
}

// path returns the path of rel inside the project.
func (r *rig) path(rel string) string { return filepath.Join(r.wd, rel) }

// snapshot takes a checkpoint of the project and fails the test when none is written.
func (r *rig) snapshot(t *testing.T) string {
	t.Helper()
	sha := r.store.Take(t.Context(), r.wd, "checkpoint")
	if sha == "" {
		t.Fatal("Take wrote no checkpoint")
	}
	return sha
}

// call returns a call running command in the project.
func (r *rig) call(id, command string) *tools.Call {
	return &tools.Call{Name: "command", ToolCallID: id, SessionID: "sess-1", Args: map[string]any{"command": command, "workdir": r.wd},
		Env: &tools.Env{Config: r.cfg, Cwd: r.wd}}
}

// run dispatches a call running command in the project, reports that it starts the way the terminal does once the command is
// approved, applies effect as what the command did, and finishes the call.
func (r *rig) run(t *testing.T, id, command string, effect func()) {
	t.Helper()
	call := r.call(id, command)
	r.registry.Dispatched(t.Context(), call)
	r.registry.Starting(t.Context(), call)
	effect()
	r.registry.Finished(call, `{"output": "", "exit_code": 0}`)
}

// restore runs a safe restore of the project to sha and fails the test unless it ran on the agent write ledger.
func (r *rig) restore(t *testing.T, sha string) *checkpoints.Restored {
	t.Helper()
	restored, err := r.store.Restore(r.wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restored.Safe {
		t.Fatal("Restore ran without the agent write ledger, want a safe restore")
	}
	return restored
}

// put writes text to path, creating the folders above it.
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// holding fails the test unless the file at path holds text.
func holding(t *testing.T, path, text string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
	if string(data) != text {
		t.Fatalf("%s holds %q, want %q", path, data, text)
	}
}

// missing fails the test unless nothing is at path.
func missing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s is still there", path)
	}
}

// TestCommandLeavesEarlierUserEditsToTheUser edits a.txt by hand after a checkpoint, runs a terminal command that changes nothing, and
// checks that a safe restore keeps the hand edit and reports it as kept.
func TestCommandLeavesEarlierUserEditsToTheUser(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	put(t, r.path("b.txt"), "agent")
	r.store.Record(r.path("b.txt"))
	put(t, r.path("a.txt"), "user")
	r.run(t, "call-1", "ls", func() {})
	restored := r.restore(t, sha)
	holding(t, r.path("a.txt"), "user")
	if !slices.Contains(restored.Edits, "a.txt") {
		t.Fatalf("Edits = %q, want a.txt kept", restored.Edits)
	}
	missing(t, r.path("b.txt"))
}

// TestCommandRecordsTheFilesItMakes runs make, which the file-changing command patterns do not name, lets it create out.bin, and checks
// that out.bin was recorded as agent-written: a safe restore removes it and lists it as restored.
func TestCommandRecordsTheFilesItMakes(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	r.run(t, "call-1", "make", func() { put(t, r.path("out.bin"), "built") })
	restored := r.restore(t, sha)
	missing(t, r.path("out.bin"))
	if !slices.Contains(restored.Files, "out.bin") {
		t.Fatalf("Files = %q, want out.bin restored", restored.Files)
	}
}

// TestCommandLeavesEditsMadeWhileItsApprovalWasOpen dispatches a command, edits a.txt by hand while the command waits for approval,
// then starts the command, which creates out.bin, and checks that a safe restore keeps the hand edit and removes only out.bin.
func TestCommandLeavesEditsMadeWhileItsApprovalWasOpen(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	call := r.call("call-1", "make")
	r.registry.Dispatched(t.Context(), call)
	put(t, r.path("a.txt"), "user")
	r.registry.Starting(t.Context(), call)
	put(t, r.path("out.bin"), "built")
	r.registry.Finished(call, `{"output": "", "exit_code": 0}`)
	restored := r.restore(t, sha)
	holding(t, r.path("a.txt"), "user")
	missing(t, r.path("out.bin"))
	if !slices.Contains(restored.Edits, "a.txt") || !slices.Contains(restored.Files, "out.bin") {
		t.Fatalf("Edits = %q, Files = %q, want a.txt kept and out.bin restored", restored.Edits, restored.Files)
	}
}

// TestRefusedCommandRecordsNothing dispatches a command, edits a.txt by hand while the command waits for approval, and finishes the call
// without it ever starting, as when the user denies it, then checks that a safe restore keeps the hand edit.
func TestRefusedCommandRecordsNothing(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	put(t, r.path("b.txt"), "agent")
	r.store.Record(r.path("b.txt"))
	call := r.call("call-1", "rm -rf build")
	r.registry.Dispatched(t.Context(), call)
	put(t, r.path("a.txt"), "user")
	r.registry.Finished(call, `{"exit_code": -1, "error": "BLOCKED: denied.", "status": "blocked"}`)
	restored := r.restore(t, sha)
	holding(t, r.path("a.txt"), "user")
	missing(t, r.path("b.txt"))
	if !slices.Contains(restored.Edits, "a.txt") {
		t.Fatalf("Edits = %q, want a.txt kept", restored.Edits)
	}
}

// TestFirstCommandInAProjectSnapshotsItOnce starts a command in a project with no checkpoint yet and checks that the first snapshot,
// taken right then, is the only one and that the command is measured from that moment: the file the command creates is recorded and a
// safe restore to that snapshot removes it.
func TestFirstCommandInAProjectSnapshotsItOnce(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "before")
	call := r.call("call-1", "make")
	r.registry.Starting(t.Context(), call)
	snapshots := r.store.Snapshots(t.Context(), r.wd)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots after the first command started = %q, want exactly one", snapshots)
	}
	put(t, r.path("out.bin"), "built")
	r.registry.Finished(call, `{"output": "", "exit_code": 0}`)
	restored := r.restore(t, snapshots[0])
	missing(t, r.path("out.bin"))
	holding(t, r.path("a.txt"), "before")
	if !slices.Contains(restored.Files, "out.bin") {
		t.Fatalf("Files = %q, want out.bin restored", restored.Files)
	}
}

// TestCommandRecordsOnlyWhatItChanged runs a file-changing command after an earlier one in the same turn took the turn's snapshot and
// after a hand edit, and checks that only the second command's own change is attributed to it: the hand edit survives a safe restore.
func TestCommandRecordsOnlyWhatItChanged(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	put(t, r.path("old.txt"), "old")
	sha := r.snapshot(t)
	r.run(t, "call-1", "touch first.txt", func() { put(t, r.path("first.txt"), "") })
	put(t, r.path("a.txt"), "user")
	r.run(t, "call-2", "rm old.txt", func() {
		if err := os.Remove(r.path("old.txt")); err != nil {
			t.Fatal(err)
		}
	})
	restored := r.restore(t, sha)
	holding(t, r.path("a.txt"), "user")
	holding(t, r.path("old.txt"), "old")
	missing(t, r.path("first.txt"))
	if !slices.Contains(restored.Edits, "a.txt") {
		t.Fatalf("Edits = %q, want a.txt kept", restored.Edits)
	}
}

// TestScriptChangesAreAttributedToTheCall runs a tool that runs code on this machine, which creates out.txt and rewrites b.txt after a
// hand edit of a.txt made while its approval was open, and checks that a safe restore removes out.txt, restores b.txt and keeps a.txt.
func TestScriptChangesAreAttributedToTheCall(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	put(t, r.path("b.txt"), "checkpoint")
	sha := r.snapshot(t)
	call := &tools.Call{Name: "script", ToolCallID: "call-1", SessionID: "sess-1", Args: map[string]any{"code": "print()"},
		Env: &tools.Env{Config: r.cfg, Cwd: r.wd}}
	r.registry.Dispatched(t.Context(), call)
	put(t, r.path("a.txt"), "user")
	r.registry.Starting(t.Context(), call)
	put(t, r.path("out.txt"), "made")
	put(t, r.path("b.txt"), "script")
	r.registry.Finished(call, `{"output": ""}`)
	restored := r.restore(t, sha)
	holding(t, r.path("a.txt"), "user")
	holding(t, r.path("b.txt"), "checkpoint")
	missing(t, r.path("out.txt"))
	if !slices.Contains(restored.Edits, "a.txt") || !slices.Contains(restored.Files, "out.txt") || !slices.Contains(restored.Files, "b.txt") {
		t.Fatalf("Edits = %q, Files = %q, want a.txt kept and out.txt and b.txt restored", restored.Edits, restored.Files)
	}
}

// TestSameCallIDInTwoSessionsRecordsBoth runs the same command with the same tool call ID in two sessions at once in one project, as a
// provider that sends no call IDs makes happen, and checks that each call's changes are recorded: a safe restore removes both files.
func TestSameCallIDInTwoSessionsRecordsBoth(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	first, second := r.call("call-1", "go test ./..."), r.call("call-1", "go test ./...")
	second.SessionID = "sess-2"
	r.registry.Starting(t.Context(), first)
	r.registry.Starting(t.Context(), second)
	put(t, r.path("a.out"), "first")
	r.registry.Finished(first, `{"output": "", "exit_code": 0}`)
	put(t, r.path("b.out"), "second")
	r.registry.Finished(second, `{"output": "", "exit_code": 0}`)
	restored := r.restore(t, sha)
	missing(t, r.path("a.out"))
	missing(t, r.path("b.out"))
	if !slices.Contains(restored.Files, "a.out") || !slices.Contains(restored.Files, "b.out") {
		t.Fatalf("Files = %q, want a.out and b.out restored", restored.Files)
	}
}

// here runs background commands with this computer's POSIX shell in the folder they name.
type here struct {
	terminal.Environment
}

func (here) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	return terminal.Command{Argv: []string{proc.Shell(), "-c", script}, Dir: dir, Env: os.Environ()}, nil
}

// heard is closed when a background command ends, once every Exiter registered on the host before it heard of the end.
type heard chan struct{}

func (heard) Backends() []terminal.Backend { return nil }

func (h heard) Exited(*config.Config, string, string) { close(h) }

// TestBackgroundCommandIsRecordedWhenItEnds starts a command that goes on running in the background and writes late.txt only after its
// call returned, and checks that once it ends a safe restore removes late.txt as the agent's change instead of keeping it as the
// user's.
func TestBackgroundCommandIsRecordedWhenItEnds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the background command is a POSIX shell script")
	}
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	gate := filepath.Join(t.TempDir(), "go")
	ended := make(heard)
	r.host.Register(ended)
	call := r.call("call-1", "make serve")
	r.registry.Dispatched(t.Context(), call)
	r.registry.Starting(t.Context(), call)
	script := "while [ ! -e " + strs.Quote(gate) + " ]; do sleep 0.1; done; echo late > late.txt"
	job, err := r.host.Jobs.Spawn(t.Context(), terminal.Launch{Config: r.cfg, Session: call.SessionID, Command: script, Cwd: r.wd, Env: here{},
		Call: call.ToolCallID})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	r.registry.Finished(call, `{"output": "Background process started", "exit_code": 0, "session_id": "`+job.ID+`"}`)
	put(t, gate, "")
	select {
	case <-ended:
	case <-time.After(time.Minute):
		t.Fatal("the background command never ended")
	}
	holding(t, r.path("late.txt"), "late\n")
	restored := r.restore(t, sha)
	missing(t, r.path("late.txt"))
	if !slices.Contains(restored.Files, "late.txt") {
		t.Fatalf("Files = %q, Edits = %q, want late.txt restored", restored.Files, restored.Edits)
	}
}

// TestCommandStartGivesUpOnceItsCallEnds holds the store lock the way another session's snapshot would, starts a command in a project
// with no checkpoint yet whose call ends meanwhile, and checks that the start returns long before the lock wait runs out and that
// nothing is recorded for the command.
func TestCommandStartGivesUpOnceItsCallEnds(t *testing.T) {
	r := rigged(t)
	put(t, r.path("a.txt"), "before")
	base := fsx.Resolved(checkpoints.Base(r.cfg))
	release, err := fsx.Lock(t.Context(), filepath.Join(filepath.Dir(base), "."+filepath.Base(base)+".lock"), 0)
	if err != nil {
		t.Fatalf("holding the store lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	call := r.call("call-1", "make")
	started := time.Now()
	r.registry.Starting(ctx, call)
	waited := time.Since(started)
	release()
	if waited >= checkpoints.LockWait/2 {
		t.Fatalf("Starting waited %s for the store lock after its call ended", waited)
	}
	sha := r.snapshot(t)
	put(t, r.path("out.bin"), "built")
	r.registry.Finished(call, `{"output": "", "exit_code": 0}`)
	restored, err := r.store.Restore(r.wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restored.Safe {
		t.Fatal("the agent write ledger holds a record for a command whose start gave up, want none")
	}
}

// TestHandedOverCommandIsRecordedWhenItEnds starts a background command under a subagent's session, hands its job to the parent
// session, ends the subagent's session, and only then lets the command write late.txt and end. It checks that a safe restore removes
// late.txt as the agent's change: the record must outlive the session that started the command, and be found when the job ends under
// the session it was handed to.
func TestHandedOverCommandIsRecordedWhenItEnds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the background command is a POSIX shell script")
	}
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	gate := filepath.Join(t.TempDir(), "go")
	ended := make(heard)
	r.host.Register(ended)
	call := r.call("call-1", "make serve")
	call.SessionID = "sess-child"
	r.registry.Dispatched(t.Context(), call)
	r.registry.Starting(t.Context(), call)
	script := "while [ ! -e " + strs.Quote(gate) + " ]; do sleep 0.1; done; echo late > late.txt"
	job, err := r.host.Jobs.Spawn(t.Context(), terminal.Launch{Config: r.cfg, Session: call.SessionID, Command: script, Cwd: r.wd, Env: here{},
		Call: call.ToolCallID})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	r.registry.Finished(call, `{"output": "Background process started", "exit_code": 0, "session_id": "`+job.ID+`"}`)
	if r.host.Jobs.Transfer(r.cfg, "sess-child", job.ID, "sess-parent", nil, "serves the pages") == nil {
		t.Fatal("Transfer refused a running job of the session")
	}
	r.forget("sess-child")
	put(t, gate, "")
	select {
	case <-ended:
	case <-time.After(time.Minute):
		t.Fatal("the background command never ended")
	}
	holding(t, r.path("late.txt"), "late\n")
	restored := r.restore(t, sha)
	missing(t, r.path("late.txt"))
	if !slices.Contains(restored.Files, "late.txt") {
		t.Fatalf("Files = %q, Edits = %q, want late.txt restored", restored.Files, restored.Edits)
	}
}

// TestKeepingABackgroundCommandHoldsUpNoOtherSession returns the call of a command still running in the background while another
// session's snapshot holds the store, and checks that the next turn of another session starts meanwhile instead of waiting for the
// store with it, and that the command is still recorded once it ends.
func TestKeepingABackgroundCommandHoldsUpNoOtherSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the background command is a POSIX shell script")
	}
	r := rigged(t)
	put(t, r.path("a.txt"), "checkpoint")
	sha := r.snapshot(t)
	gate := filepath.Join(t.TempDir(), "go")
	ended := make(heard)
	r.host.Register(ended)
	call := r.call("call-1", "make serve")
	r.registry.Dispatched(t.Context(), call)
	r.registry.Starting(t.Context(), call)
	script := "while [ ! -e " + strs.Quote(gate) + " ]; do sleep 0.1; done; echo late > late.txt"
	job, err := r.host.Jobs.Spawn(t.Context(), terminal.Launch{Config: r.cfg, Session: call.SessionID, Command: script, Cwd: r.wd, Env: here{},
		Call: call.ToolCallID})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	base := fsx.Resolved(checkpoints.Base(r.cfg))
	release, err := fsx.Lock(t.Context(), filepath.Join(filepath.Dir(base), "."+filepath.Base(base)+".lock"), 0)
	if err != nil {
		t.Fatalf("holding the store lock: %v", err)
	}
	finishing, finished := make(chan struct{}), make(chan struct{})
	go func() {
		close(finishing)
		r.registry.Finished(call, `{"output": "Background process started", "exit_code": 0, "session_id": "`+job.ID+`"}`)
		close(finished)
	}()
	<-finishing
	// Turns of another session start one after another from the moment the call begins to return, so some of them start while its
	// record waits for the store.
	stepped := make(chan struct{})
	go func() {
		for range 1000 {
			r.registry.Stepped("sess-other")
			runtime.Gosched()
		}
		close(stepped)
	}()
	select {
	case <-stepped:
	case <-time.After(checkpoints.LockWait / 3):
		release()
		t.Fatal("another session's turn waited for the store lock behind a returning background command")
	}
	release()
	select {
	case <-finished:
	case <-time.After(time.Minute):
		t.Fatal("the call never returned once the store was free")
	}
	put(t, gate, "")
	select {
	case <-ended:
	case <-time.After(time.Minute):
		t.Fatal("the background command never ended")
	}
	restored := r.restore(t, sha)
	missing(t, r.path("late.txt"))
	if !slices.Contains(restored.Files, "late.txt") {
		t.Fatalf("Files = %q, Edits = %q, want late.txt restored", restored.Files, restored.Edits)
	}
}

// TestChangesReadsWritingCommandsAndRedirects verifies that a command counts as changing files when it runs a writing program, after any
// separator, or redirects output into a file, and not when it only reads, duplicates a descriptor or writes an arrow.
func TestChangesReadsWritingCommandsAndRedirects(t *testing.T) {
	for command, want := range map[string]bool{
		"echo hi > out.txt":    true,
		"cat a >> b":           true,
		"git reset --hard":     true,
		"make && rm -rf build": true,
		"sed -i s/a/b/ f":      true,
		"ls 2>&1":              false,
		"git status":           false,
		"echo a=>b":            false,
		"":                     false,
	} {
		if got := changes(command); got != want {
			t.Errorf("changes(%q) = %v, want %v", command, got, want)
		}
	}
}
