package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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
		tracked, err := c.Track(t.Context(), cfg, p, Temp, "test", "s1", "")
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, tracked.Entry.Path)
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

	if _, err := c.Track(t.Context(), goneCfg, target, Temp, "test", "s1", ""); !errors.Is(err, ErrGone) {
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
		_, err := c.Track(t.Context(), workCfg, target, Temp, "test", "s1", "")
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

func TestRenameMigratesTrackedProfileEntriesAndMend(t *testing.T) {
	cfg, c := cleanupFixture(t)
	dirA := cfg.ProfileDir("a")
	scratch := filepath.Join(dirA, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(scratch, "tmp.txt")
	if err := os.WriteFile(target, []byte("temp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tracked, err := c.Track(t.Context(), cfg.In("a"), target, Temp, "test", "s1", ""); err != nil || !tracked.Fresh {
		t.Fatalf("Track(a) = (tracked=%v, err=%v), want true, nil", tracked.Fresh, err)
	}
	c.mend(cfg.In("a"), true)

	if err := os.Rename(dirA, cfg.ProfileDir("b")); err != nil {
		t.Fatal(err)
	}
	lines, err := c.Rename(t.Context(), "a", "b")
	if err != nil {
		t.Fatalf("Rename(a, b) error = %v", err)
	}
	if want := []string{"Kept 1 tracked cleanup path."}; !slices.Equal(lines, want) {
		t.Fatalf("Rename(a, b) lines = %v, want %v", lines, want)
	}

	plan, err := c.Plan(t.Context(), cfg.In("b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || (plan.Items[0].Due != Keep && plan.Items[0].Due != Auto) {
		t.Fatalf("Plan(b) = %+v, want 1 item with Keep or Auto (not Drop)", plan.Items)
	}
	wantPath := filepath.Join(profileDir(cfg.In("b")), "scratch", "tmp.txt")
	if plan.Items[0].Path != wantPath || plan.Items[0].Root != profileDir(cfg.In("b")) {
		t.Fatalf("migrated item = (%q, root=%q), want (%q, root=%q)", plan.Items[0].Path, plan.Items[0].Root, wantPath, profileDir(cfg.In("b")))
	}
	if _, ok := c.Mended("a"); ok {
		t.Fatal("Mended(a) remained set after Rename")
	}
	if mend, ok := c.Mended("b"); !ok || !mend.Copy {
		t.Fatalf("Mended(b) = (%+v, %v), want Copy=true", mend, ok)
	}
}

// TestAnAuditLineKeepsTheGuardsOfEveryOtherWrite verifies that the audit log is written under the same guards as the tracking
// record: a line waits out a freeze and is dropped when its profile's folder went meanwhile, a line for a profile on its way to
// being moved leaves every file closed, and a line that comes after Close neither opens the log again nor makes its folder again.
func TestAnAuditLineKeepsTheGuardsOfEveryOtherWrite(t *testing.T) {
	cfg, c := cleanupFixture(t)
	logged := func(view *config.Config) string {
		t.Helper()
		data, err := os.ReadFile(LogPath(view))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
	held := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.logs)
	}
	c.Log(cfg, "FIRST: line")
	if got := logged(cfg); !strings.Contains(got, "FIRST: line") || held() != 1 {
		t.Fatalf("audit log = %q with %d files open, want the line and its file kept open", got, held())
	}

	// A line for another profile waits while profile folders are frozen, and writes nothing once that profile's folder is gone.
	work := cfg.In("work")
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	unfreeze := c.Freeze()
	done := make(chan struct{})
	go func() {
		c.Log(work, "FROZEN: line")
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("an audit line was written while profile folders were frozen")
	case <-time.After(30 * time.Millisecond):
	}
	if fsx.Lexists(Dir(work)) {
		t.Fatalf("an audit line made %s while profile folders were frozen", Dir(work))
	}
	if err := os.RemoveAll(cfg.ProfileDir("work")); err != nil {
		t.Fatal(err)
	}
	unfreeze()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the audit line did not return after the freeze was released")
	}
	if fsx.Lexists(cfg.ProfileDir("work")) {
		t.Fatalf("an audit line made a deleted profile's folder again: %s", cfg.ProfileDir("work"))
	}

	// A profile about to be moved has its logs closed. A line that still comes is written, and every file is closed behind it.
	if err := c.CloseLogs("default"); err != nil {
		t.Fatal(err)
	}
	c.Moving(func(profile string) bool { return profile == "default" })
	c.Log(cfg, "LEAVING: line")
	if got := logged(cfg); !strings.Contains(got, "LEAVING: line") || held() != 0 {
		t.Fatalf("audit log = %q with %d files open, want the line written and no file left open", got, held())
	}
	c.Moving(func(string) bool { return false })

	// After Close nothing is written: not a line, which would open the log again and make its folder again, and not a record.
	c.Log(cfg, "BEFORE: close")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(Dir(cfg)); err != nil {
		t.Fatal(err)
	}
	c.Log(cfg, "AFTER: close")
	if fsx.Lexists(Dir(cfg)) || held() != 0 {
		t.Fatalf("an audit line after Close made %s again or left %d files open", Dir(cfg), held())
	}
	err := c.change(t.Context(), cfg, func(*Record) error { return nil })
	if !errors.Is(err, ErrClosed) || fsx.Lexists(Dir(cfg)) {
		t.Fatalf("a record change after Close = %v, want ErrClosed and no folder made again", err)
	}
}

// TestClosingWaitsForAWriteInFlight verifies that Close does not return while a record is being written, so nothing lands below a
// cleanup folder after it, and that it gives up waiting at its limit rather than hanging on a write that never ends.
func TestClosingWaitsForAWriteInFlight(t *testing.T) {
	cfg, c := cleanupFixture(t)
	entered, leave := make(chan struct{}), make(chan struct{})
	changed := make(chan error, 1)
	go func() {
		changed <- c.change(t.Context(), cfg, func(*Record) error {
			close(entered)
			<-leave
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the record change never began")
	}
	closing := make(chan error, 1)
	go func() { closing <- c.Close() }()
	select {
	case err := <-closing:
		t.Fatalf("Close returned %v while a record was being written", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(leave)
	if err := <-changed; err != nil {
		t.Fatalf("the record change in flight = %v, want it to finish", err)
	}
	select {
	case err := <-closing:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return once the write in flight ended")
	}

	// A write that never ends does not hold a second cleanup's Close past its limit.
	was := haltWait
	haltWait = 50 * time.Millisecond
	t.Cleanup(func() { haltWait = was })
	stuck := New(cfg, nil)
	stuck.writes.RLock()
	t.Cleanup(stuck.writes.RUnlock)
	closed := make(chan error, 1)
	go func() { closed <- stuck.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited past its limit for a write that never ends")
	}
}

// TestListenersHearEveryRecordWriteAndEveryRun verifies that a listener hears each tracking record write, each run start and each run
// end, and hears nothing once it stopped listening.
func TestListenersHearEveryRecordWriteAndEveryRun(t *testing.T) {
	cfg, c := cleanupFixture(t)
	var mu sync.Mutex
	heard := map[string]int{}
	stop := c.Listen(func(profile string) {
		mu.Lock()
		heard[profile]++
		mu.Unlock()
	})
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return heard["default"]
	}
	// Tracking writes the record once and backdating it writes it again.
	seedExpiredFiles(t, cfg, c, "one.tmp")
	if got := count(); got != 2 {
		t.Fatalf("after tracking a path the listener heard %d changes, want 2", got)
	}
	// A run is heard when it starts, when it writes the record and when it ends.
	if _, err := c.Run(t.Context(), cfg, ByPerson); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 5 {
		t.Fatalf("after a run the listener heard %d changes, want 5", got)
	}
	stop()
	seedExpiredFiles(t, cfg, c, "two.tmp")
	if got := count(); got != 5 {
		t.Fatalf("after stopping the listener heard %d changes, want still 5", got)
	}
}

// TestOlderIsTheNextDayATrackedPathTurns verifies that Plan.Older is the first moment after the plan at which a tracked path is a day
// older than the plan says, that a path with an age the plan could not count is left out, and that an empty plan waits for nothing.
func TestOlderIsTheNextDayATrackedPathTurns(t *testing.T) {
	now := time.Now()
	plan := Plan{At: now, Items: []Item{
		{Entry: Entry{At: now.Add(-30 * time.Hour)}, Days: 1},
		{Entry: Entry{At: now.Add(-71 * time.Hour)}, Days: 2},
		{Entry: Entry{}, Days: int(time.Duration(1<<63-1) / (24 * time.Hour))},
	}}
	if got, want := plan.Older(), now.Add(time.Hour); !got.Equal(want) {
		t.Fatalf("Older() = %v, want %v, when the second path turns three days old", got, want)
	}
	if got := (Plan{At: now}).Older(); !got.IsZero() {
		t.Fatalf("Older() of an empty plan = %v, want zero", got)
	}
}

// TestDeleteTouchesOnlyThePathItNames verifies that deleting one path refuses a path that is never deleted and leaves every other entry
// unchanged, while a run drops the missing path too.
func TestDeleteTouchesOnlyThePathItNames(t *testing.T) {
	cfg, c := cleanupFixture(t)
	paths := seedExpiredFiles(t, cfg, c, "keep.tmp", "missing.tmp", "changed.tmp")
	if err := os.Remove(paths[1]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths[2], []byte("changed by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Delete(t.Context(), cfg, paths[2]); err == nil || !strings.Contains(err.Error(), "is never deleted") {
		t.Fatalf("Delete(changed file) = %v, want it refused as never deleted", err)
	}
	run, err := c.Delete(t.Context(), cfg, paths[0])
	if err != nil || run.Deleted != 1 || len(run.Kept) != 0 {
		t.Fatalf("Delete(keep.tmp) = %+v, %v, want it deleted alone", run, err)
	}
	record, err := c.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, entry := range record.Entries {
		left = append(left, entry.Path)
	}
	if !slices.Equal(left, paths[1:]) {
		t.Fatalf("entries after Delete = %v, want the missing and the changed path still tracked", left)
	}
}

// TestAPassAtATurnsEndWritesItsLineBeforeItEnds verifies that the line a turn-end pass leaves in the audit log is written by the
// pass itself, so it is there the moment the pass is no longer running, and that a pass started any other way leaves the line out.
func TestAPassAtATurnsEndWritesItsLineBeforeItEnds(t *testing.T) {
	cfg, c := cleanupFixture(t)
	seedExpiredFiles(t, cfg, c, "one.tmp")
	if _, err := c.Run(t.Context(), cfg, BySessionEnd); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(LogPath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if want := "AUTO_QUICK (session_end): deleted=1 "; c.Busy(cfg.Profile()) || !strings.Contains(string(data), want) {
		t.Fatalf("audit log after a turn-end pass = %q, want %q in it once the pass is over", data, want)
	}
	seedExpiredFiles(t, cfg, c, "two.tmp")
	if _, err := c.Run(t.Context(), cfg, ByPerson); err != nil {
		t.Fatal(err)
	}
	if data, _ = os.ReadFile(LogPath(cfg)); strings.Count(string(data), "AUTO_QUICK") != 1 {
		t.Fatalf("audit log after a pass asked for by hand = %q, want one turn-end line only", data)
	}
}
