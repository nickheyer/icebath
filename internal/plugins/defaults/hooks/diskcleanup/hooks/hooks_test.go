package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestEndedSkipsSweepWhileProfileIsHeld(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	diskcleanupconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diskcleanupconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diskcleanupconfig.SessionEnd, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diskcleanupconfig.Checkpoints, false); err != nil {
		t.Fatal(err)
	}

	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	nested := &runner.Registry{}
	host.Register(nested)
	paused := true
	host.Pausing(func(string) string {
		if paused {
			return "paused for test"
		}
		return ""
	})

	tidy := cleanup.New(cfg, nil)
	t.Cleanup(func() {
		_ = tidy.Close()
		_ = host.Close()
		cfg.Close()
	})

	scratch := filepath.Join(cfg.ProfileDir("default"), "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(scratch, "tmp_check.txt")
	if err := os.WriteFile(testFile, []byte("scratch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tracked, err := tidy.Track(t.Context(), cfg, testFile, cleanup.Test, "test", "s1", ""); err != nil || !tracked.Fresh {
		t.Fatalf("Track() = (tracked=%v, err=%v), want true, nil", tracked.Fresh, err)
	}

	p := &points{cleanup: tidy, runs: nested, calls: map[call]before{}, tested: map[string]bool{"s1": true}, kinds: map[string]kind{}}
	p.ended(cfg, hooks.TurnEnded{Session: "s1"})

	// While held, ended does not start a sweep, so the tracked test file stays on disk and no run is recorded.
	time.Sleep(50 * time.Millisecond)
	if !fsx.Lexists(testFile) {
		t.Fatal("ended deleted tracked test file while profile was paused")
	}
	rec, err := tidy.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Last != nil {
		t.Fatalf("Last run = %+v while paused, want nil", rec.Last)
	}

	// Once unpaused, ended runs the sweep and deletes the tracked test file.
	paused = false
	p.mu.Lock()
	p.tested["s1"] = true
	p.mu.Unlock()
	p.ended(cfg, hooks.TurnEnded{Session: "s1"})

	deadline := time.Now().Add(5 * time.Second)
	for fsx.Lexists(testFile) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fsx.Lexists(testFile) {
		t.Fatal("ended did not delete tracked test file after pause lifted")
	}

	// The pass writes its line in the audit log itself, so the line is there the moment the pass is over and nothing is written
	// behind the back of whoever waited for it to end.
	for tidy.Busy(cfg.Profile()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if tidy.Busy(cfg.Profile()) {
		t.Fatal("the pass ended started is still running")
	}
	data, err := os.ReadFile(cleanup.LogPath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if want := "AUTO_QUICK (session_end): deleted=1 "; !strings.Contains(string(data), want) {
		t.Fatalf("audit log once the pass was over = %q, want %q in it", data, want)
	}
}
