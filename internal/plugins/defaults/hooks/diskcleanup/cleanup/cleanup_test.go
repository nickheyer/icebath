package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

func cleanupFixture(t *testing.T) (*config.Config, *Cleanup) {
	t.Helper()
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
	if err := cfg.Set(diskcleanupconfig.Checkpoints, false); err != nil {
		t.Fatal(err)
	}
	c := New(cfg, nil)
	t.Cleanup(func() {
		_ = c.Close()
		cfg.Close()
	})
	return cfg, c
}

func seedExpiredFiles(t *testing.T, cfg *config.Config, c *Cleanup, names ...string) []string {
	t.Helper()
	scratch := filepath.Join(cfg.ProfileDir(cfg.Profile()), "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, name := range names {
		p := filepath.Join(scratch, name)
		if err := os.WriteFile(p, []byte("temporary data"), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, _, err := c.Track(t.Context(), cfg, p, Temp, "test", "s1", "")
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, entry.Path)
	}
	// Backdate tracked timestamps so all entries qualify for automatic deletion.
	old := time.Now().UTC().Add(-30 * 24 * time.Hour)
	err := c.change(t.Context(), cfg, func(record *Record) error {
		for i := range record.Entries {
			record.Entries[i].At = old
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestMissingProfileFolderReturnsErrGoneWithoutRecreating(t *testing.T) {
	cfg, c := cleanupFixture(t)
	goneCfg := cfg.In("missing")
	goneDir := cfg.ProfileDir("missing")
	if fsx.IsDir(goneDir) {
		t.Fatalf("expected %s to be absent initially", goneDir)
	}

	tempRoot, err := os.MkdirTemp("", "icebath-cleanup-gone-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	target := filepath.Join(tempRoot, "item.tmp")
	if err := os.WriteFile(target, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.Track(t.Context(), goneCfg, target, Temp, "test", "s1", ""); !errors.Is(err, ErrGone) {
		t.Fatalf("Track(missing profile) error = %v, want ErrGone", err)
	}
	if fsx.Lexists(goneDir) {
		t.Fatalf("Track recreated missing profile folder %s", goneDir)
	}

	if _, err := c.Forget(t.Context(), goneCfg, target); !errors.Is(err, ErrGone) {
		t.Fatalf("Forget(missing profile) error = %v, want ErrGone", err)
	}
	if fsx.Lexists(goneDir) {
		t.Fatalf("Forget recreated missing profile folder %s", goneDir)
	}

	if err := Writable(goneCfg); !errors.Is(err, ErrGone) {
		t.Fatalf("Writable(missing profile) error = %v, want ErrGone", err)
	}
	if fsx.Lexists(goneDir) {
		t.Fatalf("Writable recreated missing profile folder %s", goneDir)
	}
}

func TestHaltStopsSweepSavesPartialProgressAndPreservesSchedule(t *testing.T) {
	cfg, c := cleanupFixture(t)
	paths := seedExpiredFiles(t, cfg, c, "first.tmp", "second.tmp")

	deletedFirst := make(chan struct{})
	prev := removePath
	removePath = func(ctx context.Context, path string, dir bool) error {
		if path == paths[0] {
			if err := defaultRemove(ctx, path, dir); err != nil {
				return err
			}
			close(deletedFirst)
			<-ctx.Done()
			return nil
		}
		return defaultRemove(ctx, path, dir)
	}
	t.Cleanup(func() { removePath = prev })

	runDone := make(chan error, 1)
	go func() {
		_, err := c.Run(t.Context(), cfg, BySchedule)
		runDone <- err
	}()

	select {
	case <-deletedFirst:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first file deletion")
	}

	if !c.Busy("default") {
		t.Fatal("Busy(default) = false while sweep is running, want true")
	}
	if err := c.Halt("default"); err != nil {
		t.Fatalf("Halt() error = %v, want nil", err)
	}
	if err := <-runDone; !errors.Is(err, ErrStopped) {
		t.Fatalf("Run() error = %v, want ErrStopped", err)
	}

	rec, err := c.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Entries) != 1 || rec.Entries[0].Path != paths[1] {
		t.Fatalf("remaining entries = %+v, want only %s", rec.Entries, paths[1])
	}
	if rec.Deleted != 1 || rec.Last == nil || rec.Last.Deleted != 1 {
		t.Fatalf("recorded deletions = %d / %+v, want 1", rec.Deleted, rec.Last)
	}
	if !rec.Scheduled.IsZero() {
		t.Fatalf("Scheduled = %v, want zero (unchanged after stopped scheduled pass)", rec.Scheduled)
	}
	if fsx.Lexists(paths[0]) || !fsx.Lexists(paths[1]) {
		t.Fatalf("disk state mismatch: first exists=%v second exists=%v", fsx.Lexists(paths[0]), fsx.Lexists(paths[1]))
	}
}

func TestHaltReturnsErrSlowWhenSweepIgnoresCancel(t *testing.T) {
	cfg, c := cleanupFixture(t)
	seedExpiredFiles(t, cfg, c, "stuck.tmp")

	entered := make(chan struct{})
	release := make(chan struct{})
	prevRemove := removePath
	removePath = func(ctx context.Context, path string, dir bool) error {
		close(entered)
		<-release
		return defaultRemove(ctx, path, dir)
	}
	prevWait := haltWait
	haltWait = 30 * time.Millisecond
	t.Cleanup(func() {
		removePath = prevRemove
		haltWait = prevWait
	})

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_, _ = c.Run(t.Context(), cfg, ByPerson)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sweep to enter delete")
	}

	if err := c.Halt("default"); !errors.Is(err, ErrSlow) {
		t.Fatalf("Halt() error = %v, want ErrSlow", err)
	}
	if !c.Busy("default") {
		t.Fatal("Busy(default) = false after ErrSlow, want true")
	}

	close(release)
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not finish after release")
	}
}

func TestHoldRejectsMovingRunningAndClosed(t *testing.T) {
	_, c := cleanupFixture(t)
	noop := func() {}

	c.Moving(func(profile string) bool { return profile == "relocating" })
	if _, err := c.hold("relocating", noop); !errors.Is(err, ErrMoving) {
		t.Fatalf("hold(moving) error = %v, want ErrMoving", err)
	}

	active, err := c.hold("p1", noop)
	if err != nil {
		t.Fatalf("first hold(p1) error = %v", err)
	}
	if _, err := c.hold("p1", noop); !errors.Is(err, ErrRunning) {
		t.Fatalf("second hold(p1) error = %v, want ErrRunning", err)
	}
	c.release("p1", active)

	if err := c.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := c.hold("p1", noop); !errors.Is(err, ErrClosed) {
		t.Fatalf("hold(after close) error = %v, want ErrClosed", err)
	}
}

func TestFreezeBlocksTrackUntilReleasedAndRefusesRemovedProfile(t *testing.T) {
	cfg, c := cleanupFixture(t)
	workCfg := cfg.In("work")
	workDir := cfg.ProfileDir("work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tempRoot, err := os.MkdirTemp("", "icebath-cleanup-freeze-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
	target := filepath.Join(tempRoot, "frozen.tmp")
	if err := os.WriteFile(target, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	unfreeze := c.Freeze()
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Track(t.Context(), workCfg, target, Temp, "test", "s1", "")
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("Track returned while frozen: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := os.RemoveAll(workDir); err != nil {
		t.Fatal(err)
	}
	unfreeze()

	select {
	case err := <-done:
		if !errors.Is(err, ErrGone) {
			t.Fatalf("Track after unfreeze error = %v, want ErrGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Track did not finish after unfreeze")
	}
	if fsx.Lexists(workDir) {
		t.Fatalf("profile folder %s was recreated after Freeze release", workDir)
	}
}

func TestCloseCancelsRunningSweepAndWaitsForRecord(t *testing.T) {
	cfg, c := cleanupFixture(t)
	paths := seedExpiredFiles(t, cfg, c, "one.tmp", "two.tmp")

	deletedFirst := make(chan struct{})
	prev := removePath
	removePath = func(ctx context.Context, path string, dir bool) error {
		if path == paths[0] {
			if err := defaultRemove(ctx, path, dir); err != nil {
				return err
			}
			close(deletedFirst)
			<-ctx.Done()
			return nil
		}
		return defaultRemove(ctx, path, dir)
	}
	t.Cleanup(func() { removePath = prev })

	runDone := make(chan error, 1)
	go func() {
		_, err := c.Run(t.Context(), cfg, ByPerson)
		runDone <- err
	}()

	select {
	case <-deletedFirst:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first deletion")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := <-runDone; !errors.Is(err, ErrStopped) {
		t.Fatalf("Run() error = %v, want ErrStopped", err)
	}
	rec, err := c.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Deleted != 1 || len(rec.Entries) != 1 || rec.Entries[0].Path != paths[1] {
		t.Fatalf("record after Close = %+v, want 1 deleted and only %s remaining", rec, paths[1])
	}
}
