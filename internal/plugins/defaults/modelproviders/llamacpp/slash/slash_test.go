package slash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	llamacppserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// errWent marks a command that got past every check to the engine.
var errWent = errors.New("went on to the engine")

// went runs /llamacpp line through c and reports errWent for a command that got past every check: no engine is given, so a command
// that gets past the checks panics on its first use of it, which counts as going on.
func went(ctx context.Context, c commands, call *slash.Call) (err error) {
	defer func() {
		if recover() != nil {
			err = errWent
		}
	}()
	_, err = c.local(ctx, call)
	return err
}

// TestWhatChangesTheDefaultModelIsKeptToTheUser verifies that /llamacpp use, choose, resume and add, which make a local model the
// default for new sessions or add a model provider, are refused to a sender who may not lower a protection (tools.GuardOf) before the
// engine is touched, and that the other changes, such as a download, are not held by it.
func TestWhatChangesTheDefaultModelIsKeptToTheUser(t *testing.T) {
	cfg := config.New(t.TempDir()).In("default")
	c := commands{}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, line := range []string{"use vendor/model-a", "choose model-a", "resume job-a", "add 8080"} {
		if err := went(guarded, c, &slash.Call{Argument: line, Config: cfg}); err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/llamacpp %s from a guarded sender = %v, want it refused", line, err)
		}
		if err := went(context.Background(), c, &slash.Call{Argument: line, Config: cfg}); !errors.Is(err, errWent) {
			t.Errorf("/llamacpp %s from an unguarded sender = %v, want it to go on to the engine", line, err)
		}
	}
	if err := went(guarded, c, &slash.Call{Argument: "download vendor/model-a", Config: cfg}); !errors.Is(err, errWent) {
		t.Errorf("/llamacpp download from a guarded sender = %v, want it to go on to the engine", err)
	}
}

// TestRestrictedChatsReadOnly verifies that a chat whose commands are restricted may run the verbs that change nothing, search, files
// and license among them, and engine with no argument, and is refused every verb that changes local models.
func TestRestrictedChatsReadOnly(t *testing.T) {
	cfg := config.New(t.TempDir()).In("default")
	c := commands{}
	for _, line := range []string{"search model a", "files vendor/model-a-GGUF", "license vendor/model-a-GGUF", "jobs", "engine"} {
		if err := went(context.Background(), c, &slash.Call{Argument: line, Config: cfg, Commands: []string{"llamacpp"}}); !errors.Is(err,
			errWent) {
			t.Errorf("/llamacpp %s from a restricted chat = %v, want it to go on to the engine", line, err)
		}
	}
	for _, line := range []string{"use model-a", "download vendor/model-a-GGUF", "engine cpu", "resume job-a", "refresh"} {
		err := went(context.Background(), c, &slash.Call{Argument: line, Config: cfg, Commands: []string{"llamacpp"}})
		if err == nil || !strings.Contains(err.Error(), "Only command admins") {
			t.Errorf("/llamacpp %s from a restricted chat = %v, want it refused to anyone but a command admin", line, err)
		}
	}
}

// verbed is /llamacpp over the shared verb layer and an engine in a settings folder of its own.
type verbed struct {
	cfg    *config.Config
	engine *engine.Engine
	c      commands
}

func newVerbed(t *testing.T) verbed {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	llamacppconfig.Register(cfg)
	pk := packages.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	e := engine.New(cfg, pk, nil, nil, nil)
	return verbed{cfg: cfg, engine: e, c: commands{engine: e, verbs: llamacppserver.NewVerbs(e)}}
}

// run sends /llamacpp line and returns what it said and its error.
func (v verbed) run(line string) (string, error) {
	return v.c.local(context.Background(), &slash.Call{Argument: line, Config: v.cfg})
}

// ended waits until the job id no longer runs.
func (v verbed) ended(t *testing.T, id string) engine.Job {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		changed := v.engine.JobsChanged()
		j, ok := v.engine.Job(id)
		if !ok {
			t.Fatalf("job %s is gone", id)
		}
		if j.State != engine.Running {
			return j
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("job %s still runs: %+v", id, j)
		}
	}
}

// TestVerbsRunThroughTheSharedLayer verifies that /llamacpp runs the verbs of the layer LocalModelsService runs, with its refusals and
// its words: jobs, engine, retry, check, resume, pause, and the usage of a verb given the wrong words.
func TestVerbsRunThroughTheSharedLayer(t *testing.T) {
	v := newVerbed(t)
	if said, err := v.run("jobs"); err != nil || said != "No recent local model jobs." {
		t.Fatalf("/llamacpp jobs = %q, %v, want no jobs", said, err)
	}
	for _, line := range []string{"resume job-gone", "pause job-gone"} {
		_, err := v.run(line)
		if connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), engine.ErrGone.Error()) {
			t.Fatalf("/llamacpp %s = %v, want NotFound saying the server restarted", line, err)
		}
	}
	said, err := v.run("engine cpu")
	if err != nil || !strings.Contains(said, "New servers start on the CPU engine.") || !strings.Contains(said, "/llamacpp install") {
		t.Fatalf("/llamacpp engine cpu = %q, %v, want the CPU engine chosen and how to install it", said, err)
	}
	if got := v.cfg.GetString(llamacppconfig.Backend); got != "cpu" {
		t.Fatalf("%s after /llamacpp engine cpu = %q, want cpu", llamacppconfig.Backend, got)
	}
	if said, err := v.run("engine"); err != nil || !strings.Contains(said, "Engine: CPU.") || !strings.Contains(said,
		"Package llamacpp-cpu: /programs show llamacpp-cpu.") {
		t.Fatalf("/llamacpp engine = %q, %v, want the CPU engine with its package", said, err)
	}
	if _, err := v.run("engine engine-x"); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "is not a llama.cpp engine") {
		t.Fatalf("/llamacpp engine engine-x = %v, want it refused as no engine", err)
	}
	if _, err := v.run("engine auto"); err != nil || v.cfg.GetString(llamacppconfig.Backend) != "auto" {
		t.Fatalf("/llamacpp engine auto = %v, setting %q, want auto", err, v.cfg.GetString(llamacppconfig.Backend))
	}
	if said, err := v.run("retry cpu"); err != nil || said != "The CPU engine has no startup failure to clear." {
		t.Fatalf("/llamacpp retry cpu = %q, %v, want nothing to clear", said, err)
	}
	said, err = v.run("check model-a")
	if err != nil || !strings.HasPrefix(said, "Started job ") {
		t.Fatalf("/llamacpp check model-a = %q, %v, want a started job", said, err)
	}
	jobs := v.engine.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs after /llamacpp check = %v, want one", jobs)
	}
	id := jobs[0].ID
	if j := v.ended(t, id); j.State != engine.Failed || !j.Resumable() {
		t.Fatalf("check of a model icebath did not download = %+v, want failed and resumable", j)
	}
	if said, err := v.run("jobs"); err != nil || !strings.Contains(said, "/llamacpp resume "+id) {
		t.Fatalf("/llamacpp jobs = %q, %v, want the failed job offered to resume", said, err)
	}
	said, err = v.run("resume " + id)
	if err != nil || !strings.HasPrefix(said, "Started job "+id+":") {
		t.Fatalf("/llamacpp resume %s = %q, %v, want the same job started again", id, said, err)
	}
	v.ended(t, id)
	if _, err := v.run("pause " + id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("/llamacpp pause of an ended job = %v, want FailedPrecondition", err)
	}
	for line, want := range map[string]string{
		"download":     "/llamacpp usage: download <repository> [<path>...]",
		"status extra": "/llamacpp status takes nothing after it.",
		"add port-a":   "is not a port",
		"files":        "/llamacpp usage: files <repository>",
		"nonsense":     "Unknown /llamacpp subcommand",
	} {
		if said, err := v.run(line); err != nil || !strings.Contains(said, want) {
			t.Errorf("/llamacpp %s = %q, %v, want a usage reply saying %q", line, said, err, want)
		}
	}
}
