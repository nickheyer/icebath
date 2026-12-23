package curator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type curatorFixture struct {
	cfg     *config.Config
	pause   *pause.Pause
	skills  *skills.Registry
	curator *server.Curator
}

func newCuratorFixture(t *testing.T) curatorFixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	curatorconfig.Register(cfg)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	p := pause.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, val := range map[string]any{
		curatorconfig.BackupEnabled: false,
		curatorconfig.Consolidate:   false,
		skillsconfig.Ledger:         false,
		curatorconfig.ArchiveTTL:    1,
	} {
		if err := cfg.Set(key, val); err != nil {
			t.Fatal(err)
		}
	}
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	host.Pausing(p.Held)
	skillset := &skills.Registry{}
	cur := server.Register(&coreserver.Registry{}, cfg, skillset, &host.Registry, stores, nil, nil)
	registerPause(&p.Registry, cur)
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	return curatorFixture{cfg: cfg, pause: p, skills: skillset, curator: cur}
}

func writeTestSkill(t *testing.T, root, folder, declared string) string {
	t.Helper()
	dir := filepath.Join(root, folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + declared + "\ndescription: Keeps test notes.\n---\nBody.\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func backdate(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(dir, at, at); err != nil {
		t.Fatal(err)
	}
}

func runCurator(t *testing.T, cur *server.Curator, cfg *config.Config, emit func(server.Event)) (server.Run, error) {
	t.Helper()
	type outcome struct {
		run server.Run
		err error
	}
	done := make(chan outcome, 1)
	err := cur.Begin(cfg, false, emit, func(run server.Run, err error) bool {
		done <- outcome{run: run, err: err}
		return true
	})
	if err != nil {
		return server.Run{}, err
	}
	select {
	case out := <-done:
		return out.run, out.err
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for curator run")
		return server.Run{}, nil
	}
}

func TestPauseWithInterruptOffLetsActiveCuratorFinish(t *testing.T) {
	f := newCuratorFixture(t)
	if err := f.cfg.Set(pauseconfig.Interrupt, false); err != nil {
		t.Fatal(err)
	}
	scope := f.skills.Scope(f.cfg, "")
	for _, name := range []string{"old-one", "old-two"} {
		dir := writeTestSkill(t, scope.ArchiveDir(), name, name)
		backdate(t, dir, 72*time.Hour)
	}
	var once sync.Once
	run, err := runCurator(t, f.curator, f.cfg, func(ev server.Event) {
		if ev.Status != "" {
			once.Do(func() {
				if _, _, _, err := f.pause.Engage(t.Context(), "default", "tester", "maintenance"); err != nil {
					t.Errorf("Engage() error = %v", err)
				}
			})
		}
	})
	if err != nil {
		t.Fatalf("runCurator() error = %v", err)
	}
	if run.Failure != "" {
		t.Fatalf("active curator stopped with interrupt off: failure=%q", run.Failure)
	}
	if want := []string{"old-one", "old-two"}; !slices.Equal(run.Deleted, want) {
		t.Fatalf("run.Deleted = %v, want %v", run.Deleted, want)
	}
	// Starting new work while paused is still refused.
	if err := f.curator.Begin(f.cfg, false, nil, nil); err == nil {
		t.Fatal("Begin() succeeded while profile is paused")
	}
}

func TestPauseWithInterruptOnStopsCuratorWithPausedReason(t *testing.T) {
	f := newCuratorFixture(t)
	if err := f.cfg.Set(pauseconfig.Interrupt, true); err != nil {
		t.Fatal(err)
	}
	scope := f.skills.Scope(f.cfg, "")
	for _, name := range []string{"old-one", "old-two"} {
		dir := writeTestSkill(t, scope.ArchiveDir(), name, name)
		backdate(t, dir, 72*time.Hour)
	}
	var once sync.Once
	run, err := runCurator(t, f.curator, f.cfg, func(ev server.Event) {
		if ev.Status != "" {
			once.Do(func() {
				if _, _, _, err := f.pause.Engage(t.Context(), "default", "tester", "maintenance"); err != nil {
					t.Errorf("Engage() error = %v", err)
				}
			})
		}
	})
	if err != nil {
		t.Fatalf("runCurator() error = %v", err)
	}
	if strings.Contains(run.Failure, "Failed to read skills") {
		t.Fatalf("run.Failure misreported pause as read error: %q", run.Failure)
	}
	if strings.Contains(run.Failure, "Nothing starts automatically") {
		t.Fatalf("run.Failure used chat delivery notice instead of curator pause cause: %q", run.Failure)
	}
	if !strings.Contains(run.Failure, "was paused") || !strings.Contains(run.Failure, "so the curator stopped. Changes made so far are saved in Runs.") {
		t.Fatalf("run.Failure = %q, want paused curator reason", run.Failure)
	}
}

func TestScheduledPurgeKeepsLockedAndPinnedArchives(t *testing.T) {
	f := newCuratorFixture(t)
	scope := f.skills.Scope(f.cfg, "")
	userCtx := skills.As(context.Background(), skills.ActorUser)
	for _, name := range []string{"locked-skill", "pinned-skill", "free-skill"} {
		writeTestSkill(t, scope.Dir(), name, name)
		if err := scope.Created(userCtx, name, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := scope.SetLocked(userCtx, "locked-skill", true); err != nil {
		t.Fatal(err)
	}
	if err := scope.SetPinned(userCtx, "pinned-skill", true); err != nil {
		t.Fatal(err)
	}
	// A fresh collision entry causes archiving locked-skill to use a timestamped archive folder name.
	writeTestSkill(t, scope.ArchiveDir(), "locked-skill", "unrelated-fresh")

	lockedDest, err := scope.Archive(userCtx, "locked-skill")
	if err != nil {
		t.Fatal(err)
	}
	pinnedDest, err := scope.Archive(userCtx, "pinned-skill")
	if err != nil {
		t.Fatal(err)
	}
	freeDest, err := scope.Archive(userCtx, "free-skill")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lockedDest, pinnedDest, freeDest} {
		backdate(t, dir, 72*time.Hour)
	}

	run, err := runCurator(t, f.curator, f.cfg, nil)
	if err != nil {
		t.Fatalf("runCurator() error = %v", err)
	}
	if run.Failure != "" {
		t.Fatalf("run.Failure = %q", run.Failure)
	}
	if want := []string{"free-skill"}; !slices.Equal(run.Deleted, want) {
		t.Fatalf("run.Deleted = %v, want %v", run.Deleted, want)
	}
	if !fsx.IsDir(lockedDest) {
		t.Fatalf("locked archive %s was deleted by scheduled run", lockedDest)
	}
	if !fsx.IsDir(pinnedDest) {
		t.Fatalf("pinned archive %s was deleted by scheduled run", pinnedDest)
	}
	if fsx.IsDir(freeDest) {
		t.Fatalf("unlocked archive %s survived scheduled run", freeDest)
	}

	// Manual purge confirmation list marks locked entries and still allows the user to purge them.
	listed, _, err := f.curator.Purge(t.Context(), f.cfg, 1, true)
	if err != nil {
		t.Fatalf("Purge(dryRun) error = %v", err)
	}
	lockedFolder := filepath.Base(lockedDest)
	if !slices.Contains(listed, lockedFolder+" (locked)") || !slices.Contains(listed, "pinned-skill") {
		t.Fatalf("Purge(dryRun) = %v, want %q and %q", listed, lockedFolder+" (locked)", "pinned-skill")
	}
	if _, _, err := f.curator.Purge(t.Context(), f.cfg, 1, false); err != nil {
		t.Fatalf("Purge(user) error = %v", err)
	}
	if fsx.IsDir(lockedDest) || fsx.IsDir(pinnedDest) {
		t.Fatalf("manual user Purge left directories behind: locked=%t pinned=%t", fsx.IsDir(lockedDest), fsx.IsDir(pinnedDest))
	}
}
