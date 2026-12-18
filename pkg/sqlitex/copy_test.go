package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// copyFolders contains directory names used in copy and restore tests, including characters requiring URI escaping.
var copyFolders = []string{"plain", "x#y", "x%23y", "x y"}

// writeFiles creates each file with its given content.
func writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// copyDatabase creates a database at path in the given journal mode with rows numbered from 1 in table rows, then closes it.
func copyDatabase(t *testing.T, path, mode string, rows int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	conn, release := walConnect(t, path, "_pragma=busy_timeout(5000)")
	defer release()
	var got string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode="+mode).Scan(&got); err != nil || got != mode {
		t.Fatalf("journal_mode for %s = %q (err=%v); expected %q", path, got, err, mode)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER, body TEXT)")
	if _, err := conn.ExecContext(context.Background(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO rows SELECT i, hex(zeroblob(500)) FROM n`, rows); err != nil {
		t.Fatalf("failed to populate %s: %v", path, err)
	}
}

// copyCount returns the row count in table rows at path using a read-only connection.
func copyCount(t *testing.T, path string) int {
	t.Helper()
	conn, release := walConnect(t, path, "mode=ro&_pragma=busy_timeout(5000)")
	defer release()
	return walCount(t, conn)
}

// copyIntact fails the test unless Check reports Good with integrity_check enabled.
func copyIntact(t *testing.T, path string) {
	t.Helper()
	if verdict := Check(context.Background(), path, true, true, 0); verdict.Valid != Good {
		t.Fatalf("copy %s failed integrity check: %s", path, verdict.Message)
	}
}

// copyBackup creates dst, opens a read-only connection to src, optionally runs begin, and passes a new backup to drive.
func copyBackup(t *testing.T, src, dst string, begin func(*sql.Conn) error, drive func(*sqlite.Backup) error) error {
	t.Helper()
	if err := create(dst); err != nil {
		t.Fatal(err)
	}
	conn, release := walConnect(t, src, "mode=ro&_pragma=busy_timeout(0)")
	defer release()
	if begin != nil {
		if err := begin(conn); err != nil {
			return err
		}
	}
	to, err := URI(dst, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	return conn.Raw(func(driverConn any) error {
		b, err := driverConn.(backups).NewBackup(to)
		if err != nil {
			return err
		}
		return drive(b)
	})
}

// copyStaged returns any leftover .restore filenames in dir.
func copyStaged(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".restore") {
			left = append(left, entry.Name())
		}
	}
	return left
}

// restorePair creates a 5-row WAL live database and a 1-row rollback-journal snapshot under dir.
func restorePair(t *testing.T, dir string) (string, string) {
	t.Helper()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, live, "wal", 5)
	copyDatabase(t, snapshot, "delete", 1)
	return live, snapshot
}

// TestJournals verifies the order of SQLite journal paths returned by Journals.
func TestJournals(t *testing.T) {
	if got := Journals("/x/state.db"); !slices.Equal(got, []string{"/x/state.db-wal", "/x/state.db-shm", "/x/state.db-journal"}) {
		t.Fatalf("Journals returned %v", got)
	}
}

// TestFootprint verifies that Footprint sums the main database and existing journals, and fails if the main file is missing.
func TestFootprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if _, err := Footprint(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing database returned %v", err)
	}
	writeFiles(t, map[string]string{path: "12345", path + "-wal": "123", path + "-journal": "1"})
	if got, err := Footprint(path); err != nil || got != 9 {
		t.Fatalf("Footprint = %d (err=%v); expected 9", got, err)
	}
}

// TestPublishCopiesEveryMember verifies Publish copies all existing files privately, preserves modtimes, and cleans up staging files.
func TestPublishCopiesEveryMember(t *testing.T) {
	dir := t.TempDir()
	src, staging, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "state.db.backup-staging-1"), filepath.Join(dir, "state.db.copy")
	writeFiles(t, map[string]string{src: "main", src + "-wal": "log", src + "-journal": "journal"})
	changed := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, changed, changed); err != nil {
		t.Fatal(err)
	}
	if err := Publish(src, staging, dst); err != nil {
		t.Fatal(err)
	}
	for suffix, text := range map[string]string{"": "main", "-wal": "log", "-journal": "journal"} {
		got, err := os.ReadFile(dst + suffix)
		if err != nil || string(got) != text {
			t.Fatalf("published file %q = %q (err=%v); expected %q", suffix, got, err, text)
		}
		if _, err := os.Lstat(staging + suffix); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("staging file %q remained: %v", suffix, err)
		}
	}
	if _, err := os.Lstat(dst + "-shm"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("missing -shm sidecar was published")
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(changed) {
		t.Fatalf("published modtime = %s; expected %s", info.ModTime(), changed)
	}
	if info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("published copy permissions too broad: %v", info.Mode().Perm())
	}
}

// TestPublishLeavesNothingWhenItFails verifies Publish removes files it created on error while leaving pre-existing staging files untouched.
func TestPublishLeavesNothingWhenItFails(t *testing.T) {
	dir := t.TempDir()
	src, staging, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "state.db.staging"), filepath.Join(dir, "state.db.copy")
	writeFiles(t, map[string]string{src: "main", src + "-wal": "log"})
	// Pre-existing staging file blocks staging the WAL after the main file succeeds.
	writeFiles(t, map[string]string{staging + "-wal": "in the way"})
	if err := Publish(src, staging, dst); err == nil {
		t.Fatal("Publish succeeded despite pre-existing staging file")
	}
	for _, name := range []string{staging, dst, dst + "-wal"} {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s remained after failure: %v", name, err)
		}
	}
	if got, err := os.ReadFile(staging + "-wal"); err != nil || string(got) != "in the way" {
		t.Fatalf("failure removed pre-existing file: %q, %v", got, err)
	}
}

// TestPublishTakesBackWhatItMovedWhenAMoveFails verifies Publish rolls back moved sidecars and staging files if renaming the main file fails.
func TestPublishTakesBackWhatItMovedWhenAMoveFails(t *testing.T) {
	dir := t.TempDir()
	src, staging, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "state.db.backup-staging-1"), filepath.Join(dir, "state.db.copy")
	writeFiles(t, map[string]string{src: "main", src + "-wal": "log", src + "-journal": "journal"})
	// Non-empty directory at dst causes the main file rename to fail after sidecars are renamed.
	if err := os.MkdirAll(filepath.Join(dst, "kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Publish(src, staging, dst); err == nil {
		t.Fatal("Publish succeeded despite non-empty directory at dst")
	}
	for _, name := range []string{staging, staging + "-wal", staging + "-journal", dst + "-wal", dst + "-journal"} {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s remained after failed rename: %v", name, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dst, "kept")); err != nil || !info.IsDir() {
		t.Fatalf("existing directory at dst was altered: %v", err)
	}
	for suffix, text := range map[string]string{"": "main", "-wal": "log", "-journal": "journal"} {
		if got, err := os.ReadFile(src + suffix); err != nil || string(got) != text {
			t.Fatalf("source %q = %q after failure (err=%v); expected %q", suffix, got, err, text)
		}
	}
}

// TestDigestTellsImagesApart verifies Digest detects changes in any member file and distinguishes byte boundaries between main and WAL files.
func TestDigestTellsImagesApart(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	writeFiles(t, map[string]string{a: "pages", b: "pages"})
	first, err := Digest(a)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Digest(b); err != nil || second != first {
		t.Fatalf("identical images produced different digests: %v", err)
	}
	writeFiles(t, map[string]string{b + "-wal": "frame"})
	if second, _ := Digest(b); second == first {
		t.Fatal("adding WAL did not change digest")
	}
	writeFiles(t, map[string]string{a: "pagesf", a + "-wal": "rame", b: "pages", b + "-wal": "frame"})
	if left, _ := Digest(a); left == mustDigest(t, b) {
		t.Fatal("digest failed to distinguish bytes split differently between main and WAL")
	}
	if _, err := Digest(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("Digest succeeded on missing file")
	}
}

// mustDigest computes Digest(path) or fails the test.
func mustDigest(t *testing.T, path string) string {
	t.Helper()
	digest, err := Digest(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// TestCopyMakesAPrivateWholeCopy verifies Copy produces an intact 0600 copy across journal modes and special URI path characters.
func TestCopyMakesAPrivateWholeCopy(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"wal", "delete"} {
		for _, name := range copyFolders {
			dir := filepath.Join(t.TempDir(), name)
			src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
			copyDatabase(t, src, mode, 3000)
			if err := Copy(ctx, src, dst, time.Second); err != nil {
				t.Fatalf("Copy(%s, %q) failed: %v", mode, name, err)
			}
			if got := copyCount(t, dst); got != 3000 {
				t.Fatalf("Copy(%s, %q) row count = %d; expected 3000", mode, name, got)
			}
			copyIntact(t, dst)
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if os.PathSeparator == '/' && info.Mode().Perm() != 0o600 {
				t.Fatalf("Copy(%s) permissions = %v; expected 0600", mode, info.Mode().Perm())
			}
		}
	}
}

// TestCopyOfAMissingDatabaseLeavesNoCopy verifies Copy fails cleanly without leaving a destination file when src is missing.
func TestCopyOfAMissingDatabaseLeavesNoCopy(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "copy.db")
	if err := Copy(t.Context(), filepath.Join(dir, "state.db"), dst, time.Second); err == nil {
		t.Fatal("Copy succeeded on missing database")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed Copy left %s: %v", dst, err)
	}
}

// TestCopyRefusesATakenName verifies Copy fails without modifying an existing file at dst.
func TestCopyRefusesATakenName(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 1)
	writeFiles(t, map[string]string{dst: "kept"})
	if err := Copy(t.Context(), src, dst, time.Second); err == nil {
		t.Fatal("Copy overwrote existing destination file")
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "kept" {
		t.Fatalf("destination file = %q (err=%v); expected \"kept\"", got, err)
	}
}

// TestCopyGivesUpOnADatabaseHeldAlone verifies Copy times out on an exclusive lock without leaving dst, then succeeds once released.
func TestCopyGivesUpOnADatabaseHeldAlone(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 10)
	holder, release := walConnect(t, src, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, holder, "BEGIN EXCLUSIVE")
	if err := Copy(ctx, src, dst, 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), "stayed busy") {
		t.Fatalf("Copy on exclusively locked database returned %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("timed-out Copy left %s: %v", dst, err)
	}
	walExec(t, holder, "ROLLBACK")
	if err := Copy(ctx, src, dst, 200*time.Millisecond); err != nil {
		t.Fatalf("Copy failed after lock release: %v", err)
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("copy row count = %d; expected 10", got)
	}
}

// TestLoggedCopyReadsOneSnapshot verifies a pinned WAL copy excludes concurrent commits made between backup steps.
func TestLoggedCopyReadsOneSnapshot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "wal", 3000)
	writer, release := walConnect(t, src, "_pragma=busy_timeout(5000)")
	defer release()
	// The read transaction started by pin stays open until copyBackup closes the source connection.
	err := copyBackup(t, src, dst, func(conn *sql.Conn) error {
		return pin(ctx, conn, src, time.Second)
	}, func(b *sqlite.Backup) error {
		more, err := b.Step(firstStep)
		if left := b.Remaining(); err != nil || !more || left <= 0 {
			b.Finish()
			return fmt.Errorf("first step returned (%v, %v) with %d pages remaining", more, err, left)
		}
		if _, err := writer.ExecContext(ctx, "INSERT INTO rows SELECT n + 3000, body FROM rows WHERE n <= 500"); err != nil {
			b.Finish()
			return fmt.Errorf("concurrent write failed during backup: %w", err)
		}
		return run(ctx, b, time.Second, busyPause, pace.batch, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := copyCount(t, dst); got != 3000 {
		t.Fatalf("copy row count = %d; expected 3000", got)
	}
	copyIntact(t, dst)
	if got := walCount(t, writer); got != 3500 {
		t.Fatalf("source row count = %d after write; expected 3500", got)
	}
}

// TestLoggedCopyFinishesUnderAWriter verifies a WAL copy completes intact under continuous concurrent writes.
func TestLoggedCopyFinishesUnderAWriter(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "wal", 2000)
	writer, release := walConnect(t, src, "_pragma=busy_timeout(5000)")
	defer release()
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := writer.ExecContext(context.Background(), "INSERT INTO rows VALUES (0, 'live')"); err != nil {
				done <- err
				return
			}
		}
	}()
	bounded, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := Copy(bounded, src, dst, 10*time.Second)
	close(stop)
	if failed := <-done; failed != nil {
		t.Fatalf("writer failed during Copy: %v", failed)
	}
	if err != nil {
		t.Fatalf("Copy under concurrent writer failed: %v", err)
	}
	copyIntact(t, dst)
	if got := copyCount(t, dst); got < 2000 {
		t.Fatalf("copy row count = %d; expected >= 2000", got)
	}
}

// TestRollbackCopyLetsAWriterCommitBetweenSteps verifies a rollback-journal copy yields between steps so writers can commit.
func TestRollbackCopyLetsAWriterCommitBetweenSteps(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 3000)
	writer, release := walConnect(t, src, "_pragma=busy_timeout(0)")
	defer release()
	err := copyBackup(t, src, dst, nil, func(b *sqlite.Backup) error {
		if more, err := b.Step(firstStep); err != nil || !more {
			b.Finish()
			return fmt.Errorf("first step returned (%v, %v)", more, err)
		}
		if _, err := writer.ExecContext(ctx, "INSERT INTO rows VALUES (3001, 'live')"); err != nil {
			b.Finish()
			return fmt.Errorf("writer could not commit between steps: %w", err)
		}
		return stepped(ctx, src, b, time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	copyIntact(t, dst)
	if got := copyCount(t, dst); got != 3001 {
		t.Fatalf("copy row count = %d; expected 3001", got)
	}
}

// TestCopyStopsWithinOneStepOfItsContext verifies Copy aborts on a canceled context before starting or within one step.
func TestCopyStopsWithinOneStepOfItsContext(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src := filepath.Join(dir, "state.db")
	copyDatabase(t, src, "wal", 3000)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	dst := filepath.Join(dir, "copy.db")
	if err := Copy(ended, src, dst, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy with canceled context returned %v; expected context.Canceled", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("canceled Copy left %s: %v", dst, err)
	}
	stopping, stop := context.WithCancel(ctx)
	defer stop()
	calls := 0
	err := copyBackup(t, src, filepath.Join(dir, "stepped.db"), nil, func(b *sqlite.Backup) error {
		return run(stopping, b, time.Second, busyPause, func(pace) int32 {
			calls++
			if calls == 2 {
				stop()
			}
			return firstStep
		}, nil)
	})
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("run with canceled context returned %v after %d steps; expected context.Canceled after 2", err, calls)
	}
}

// TestRestoreWritesThePagesInPlace verifies Restore overwrites pages in place while preserving file identity and snapshot permissions.
func TestRestoreWritesThePagesInPlace(t *testing.T) {
	ctx := t.Context()
	for _, name := range copyFolders {
		live, snapshot := restorePair(t, filepath.Join(t.TempDir(), name))
		if err := os.Chmod(snapshot, 0o640); err != nil {
			t.Fatal(err)
		}
		reader, release := walConnect(t, live, "_pragma=busy_timeout(5000)")
		if got := walCount(t, reader); got != 5 {
			t.Fatalf("live row count = %d; expected 5", got)
		}
		before, err := os.Stat(live)
		if err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, snapshot, live, 5*time.Second); err != nil {
			t.Fatalf("Restore in %q failed: %v", name, err)
		}
		if got := walCount(t, reader); got != 1 {
			t.Fatalf("open connection read %d rows after restore; expected 1", got)
		}
		release()
		after, err := os.Stat(live)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) {
			t.Fatal("Restore replaced file instead of overwriting pages in place")
		}
		if os.PathSeparator == '/' && after.Mode().Perm() != 0o640 {
			t.Fatalf("restored permissions = %v; expected 0640", after.Mode().Perm())
		}
		if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
			t.Fatalf("Restore left staging files: %v", left)
		}
	}
}

// TestRestoreRefusesASnapshotThatFailsItsCheck verifies invalid or missing snapshots are rejected without modifying live.
func TestRestoreRefusesASnapshotThatFailsItsCheck(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, _ := restorePair(t, dir)
	zeroed := filepath.Join(dir, "zeroed.db")
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	before := mustDigest(t, live)
	if err := Restore(ctx, zeroed, live, time.Second); err == nil || !strings.Contains(err.Error(), "failed verification") {
		t.Fatalf("Restore of zeroed snapshot returned %v", err)
	}
	if err := RestoreWith(ctx, filepath.Join(dir, "missing.db"), live, time.Second, func() error { return nil }); err == nil {
		t.Fatal("Restore of missing snapshot succeeded")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("refused Restore modified live database")
	}
}

// TestRestoreRunsTheStepBeforeWhileWritersWait verifies the pre-restore hook runs once under the write lock before any page is overwritten.
func TestRestoreRunsTheStepBeforeWhileWritersWait(t *testing.T) {
	ctx := t.Context()
	live, snapshot := restorePair(t, t.TempDir())
	ran := 0
	err := RestoreWith(ctx, snapshot, live, 5*time.Second, func() error {
		ran++
		addr, err := URI(live, "_pragma=busy_timeout(0)")
		if err != nil {
			return err
		}
		other, release, err := open(ctx, addr)
		if err != nil {
			return err
		}
		defer release()
		if _, err := other.ExecContext(ctx, "INSERT INTO rows VALUES (99, 'late')"); !busy(err) {
			return fmt.Errorf("concurrent write was not blocked during hook: %v", err)
		}
		var rows int
		if err := other.QueryRowContext(ctx, "SELECT COUNT(*) FROM rows").Scan(&rows); err != nil || rows != 5 {
			return fmt.Errorf("live row count during hook = %d (err=%v); expected 5", rows, err)
		}
		return nil
	})
	if err != nil || ran != 1 {
		t.Fatalf("RestoreWith returned %v (ran=%d); expected nil (ran=1)", err, ran)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("restored row count = %d; expected 1", got)
	}
}

// TestRestoreStopsWhenTheStepBeforeFails verifies a failing pre-restore hook aborts RestoreWith with *Unpublished and leaves live unchanged.
func TestRestoreStopsWhenTheStepBeforeFails(t *testing.T) {
	ctx := t.Context()
	live, snapshot := restorePair(t, t.TempDir())
	failure := errors.New("backup copy failed")
	ran := 0
	err := RestoreWith(ctx, snapshot, live, time.Second, func() error {
		ran++
		return failure
	})
	var unpublished *Unpublished
	if !errors.As(err, &unpublished) || !errors.Is(err, failure) || ran != 1 {
		t.Fatalf("RestoreWith returned %v (ran=%d); expected *Unpublished wrapping failure", err, ran)
	}
	if got := copyCount(t, live); got != 5 {
		t.Fatalf("live row count = %d after aborted restore; expected 5", got)
	}
}

// TestRestoreRefusesAnEmptySnapshotWithAStepBefore verifies a single-page empty snapshot is rejected with a hook and accepted without one.
func TestRestoreRefusesAnEmptySnapshotWithAStepBefore(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, _ := restorePair(t, dir)
	empty := filepath.Join(dir, "empty.db")
	conn, release := walConnect(t, empty, "")
	walExec(t, conn, "PRAGMA user_version = 7")
	release()
	ran := 0
	err := RestoreWith(ctx, empty, live, time.Second, func() error {
		ran++
		return nil
	})
	var unpublished *Unpublished
	if !errors.As(err, &unpublished) || unpublished.Err != nil || ran != 0 {
		t.Fatalf("RestoreWith on empty snapshot returned %v (ran=%d); expected *Unpublished with nil Err and ran=0", err, ran)
	}
	if got := copyCount(t, live); got != 5 {
		t.Fatalf("live row count = %d after aborted restore; expected 5", got)
	}
	if err := Restore(ctx, empty, live, time.Second); err != nil {
		t.Fatalf("Restore on empty snapshot without hook failed: %v", err)
	}
	reader, release := walConnect(t, live, "mode=ro")
	defer release()
	var tables int
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("restored table count = %d (err=%v); expected 0", tables, err)
	}
}

// TestRestorePlacesAMissingDatabase verifies RestoreWith creates a missing destination after running the hook and copies permissions.
func TestRestorePlacesAMissingDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	_, snapshot := restorePair(t, dir)
	if err := os.Chmod(snapshot, 0o640); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "new", "state.db")
	ran := 0
	err := RestoreWith(ctx, snapshot, live, time.Second, func() error {
		ran++
		if _, err := os.Lstat(live); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("destination existed before hook ran: %v", err)
		}
		return nil
	})
	if err != nil || ran != 1 {
		t.Fatalf("RestoreWith for missing database returned %v (ran=%d)", err, ran)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("placed database row count = %d; expected 1", got)
	}
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if os.PathSeparator == '/' && info.Mode().Perm() != 0o640 {
		t.Fatalf("placed permissions = %v; expected 0640", info.Mode().Perm())
	}
	if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
		t.Fatalf("RestoreWith left staging files: %v", left)
	}
}

// TestRestoreReplacesAFileThatHoldsNoDatabase verifies Restore replaces a non-SQLite file and removes stale journals beside it.
func TestRestoreReplacesAFileThatHoldsNoDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300), live + "-wal": "stale log"})
	if err := Restore(ctx, snapshot, live, time.Second); err != nil {
		t.Fatalf("Restore over non-SQLite file failed: %v", err)
	}
	if _, err := os.Lstat(live + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stale WAL remained after replacement: %v", err)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("replaced database row count = %d; expected 1", got)
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("Restore left staging files: %v", left)
	}
}

// TestRestoreWillNotReplaceAFileThisProcessHolds verifies Restore refuses to replace a non-SQLite file open in this process.
func TestRestoreWillNotReplaceAFileThisProcessHolds(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300)})
	held, err := os.Open(live)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before := mustDigest(t, live)
	if err := Restore(ctx, snapshot, live, time.Second); err == nil {
		t.Fatal("Restore replaced a file open in this process")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("refused Restore modified file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("refused Restore left staging files: %v", left)
	}
}

// TestReclaimRemovesWhatStoppedRestoresLeft verifies reclaim deletes old foreign staging files, sidecars, and .replacing- journals
// while keeping recent, own-PID, and unrelated files.
func TestReclaimRemovesWhatStoppedRestoresLeft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	other := strconv.Itoa(os.Getpid() + 1)
	stale := filepath.Join(dir, ".state.db."+other+".k3.restore")
	fresh := filepath.Join(dir, ".state.db."+other+".k4.restore")
	own := filepath.Join(dir, ".state.db."+strconv.Itoa(os.Getpid())+".k5.restore")
	shaped := filepath.Join(dir, ".state.db.12-3.restore")
	staleAside := filepath.Join(dir, "state.db-wal.replacing-"+other+"-1000")
	freshAside := filepath.Join(dir, "state.db-shm.replacing-"+other+"-2000")
	ownAside := filepath.Join(dir, "state.db-journal.replacing-"+strconv.Itoa(os.Getpid())+"-3000")
	badAside := filepath.Join(dir, "state.db-wal.replacing-notapid-4000")
	writeFiles(t, map[string]string{
		stale: "copy", stale + "-journal": "journal", fresh: "copy", own: "copy", shaped: "copy",
		staleAside: "wal", freshAside: "shm", ownAside: "journal", badAside: "wal",
	})
	old := time.Now().Add(-3 * time.Hour)
	for _, name := range []string{stale, stale + "-journal", own, shaped, staleAside, ownAside, badAside} {
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	reclaim(path)
	for name, kept := range map[string]bool{
		stale: false, stale + "-journal": false, fresh: true, own: true, shaped: true,
		staleAside: false, freshAside: true, ownAside: true, badAside: true,
	} {
		_, err := os.Lstat(name)
		if there := err == nil; there != kept {
			t.Fatalf("%s exists = %v; expected %v", filepath.Base(name), there, kept)
		}
	}
}

// TestSwapTargetReportsUnrestoredJournal verifies swapTargetWith reports the aside path and wraps both rename errors
// when the staged rename fails and rolling back one moved journal also fails.
func TestSwapTargetReportsUnrestoredJournal(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.db")
	staged := filepath.Join(dir, ".state.db.staged.restore")
	wal := target + "-wal"
	shm := target + "-shm"
	writeFiles(t, map[string]string{target: "old", wal: "wal-bytes", shm: "shm-bytes", staged: "new"})

	stageErr := errors.New("staged rename blocked")
	rollbackErr := errors.New("wal restore blocked")
	var walAside string
	err := swapTargetWith(staged, target, func(from, to string) error {
		if from == wal && strings.Contains(to, ".replacing-") {
			walAside = to
		}
		if from == staged && to == target {
			return stageErr
		}
		if from == walAside && to == wal {
			return rollbackErr
		}
		return os.Rename(from, to)
	})
	if err == nil {
		t.Fatal("swapTargetWith succeeded; expected combined failure")
	}
	if walAside == "" || !strings.Contains(err.Error(), walAside) {
		t.Fatalf("error %q does not name unrestored aside path %q", err.Error(), walAside)
	}
	if !errors.Is(err, stageErr) || !errors.Is(err, rollbackErr) {
		t.Fatalf("error %v does not wrap both stageErr and rollbackErr", err)
	}
	// The other moved journal (shm) must still be restored.
	if _, statErr := os.Lstat(shm); statErr != nil {
		t.Fatalf("expected %s to be restored after partial rollback failure: %v", shm, statErr)
	}
}

// TestRestoreServesTheSnapshotOverAHotLog verifies Restore overwrites an uncheckpointed hot WAL database and leaves no stale journals.
func TestRestoreServesTheSnapshotOverAHotLog(t *testing.T) {
	ctx := t.Context()
	main, log := checkLogged(t, filepath.Join(t.TempDir(), "state.db"))
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	writeFiles(t, map[string]string{live: string(main), live + "-wal": string(log)})
	copyDatabase(t, snapshot, "delete", 1)
	if err := Restore(ctx, snapshot, live, 5*time.Second); err != nil {
		t.Fatalf("Restore over hot WAL failed: %v", err)
	}
	for _, journal := range Journals(live) {
		if _, err := os.Lstat(journal); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s remained after Restore: %v", filepath.Base(journal), err)
		}
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("restored row count = %d; expected 1", got)
	}
}

// TestRestoreRefusesASnapshotThatCantBeCheckedNow verifies Restore refuses a locked snapshot with a retry message and leaves live unchanged.
func TestRestoreRefusesASnapshotThatCantBeCheckedNow(t *testing.T) {
	ctx := t.Context()
	live, snapshot := restorePair(t, t.TempDir())
	holder, release := walConnect(t, snapshot, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, holder, "BEGIN EXCLUSIVE")
	defer walExec(t, holder, "ROLLBACK")
	before := mustDigest(t, live)
	if err := Restore(ctx, snapshot, live, time.Second); err == nil || !strings.Contains(err.Error(), "Cannot verify snapshot") {
		t.Fatalf("Restore of locked snapshot returned %v", err)
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("refused Restore modified live database")
	}
}

// TestRollbackCopyEndsUnderAWriter verifies a rollback-journal Copy terminates cleanly under continuous writes without failing the writer.
func TestRollbackCopyEndsUnderAWriter(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 2000)
	writer, release := walConnect(t, src, "_pragma=busy_timeout(5000)")
	defer release()
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			var rows, size int64
			if err := writer.QueryRowContext(context.Background(), "SELECT COUNT(*), SUM(length(body)) FROM rows").Scan(&rows, &size); err != nil {
				done <- err
				return
			}
			if _, err := writer.ExecContext(context.Background(), "INSERT INTO rows VALUES (0, 'live')"); err != nil {
				done <- err
				return
			}
		}
	}()
	bounded, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := Copy(bounded, src, dst, 10*time.Second)
	close(stop)
	if failed := <-done; failed != nil {
		t.Fatalf("writer failed during Copy: %v", failed)
	}
	switch {
	case bounded.Err() != nil:
		t.Fatalf("Copy under continuous writer timed out: %v", err)
	case err != nil:
		if _, left := os.Lstat(dst); !errors.Is(left, fs.ErrNotExist) {
			t.Fatalf("refused Copy (%v) left %s: %v", err, dst, left)
		}
	default:
		copyIntact(t, dst)
		if got := copyCount(t, dst); got < 2000 {
			t.Fatalf("copy row count = %d; expected >= 2000", got)
		}
	}
}

// TestPlaceWritesIntoADatabaseMadeMeanwhile verifies place falls back to in-place restorePages if dst is created concurrently.
func TestPlaceWritesIntoADatabaseMadeMeanwhile(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, snapshot := restorePair(t, dir)
	reader, release := walConnect(t, live, "_pragma=busy_timeout(5000)")
	defer release()
	made, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	if err := place(ctx, snapshot, live, 5*time.Second, func() error {
		ran++
		return nil
	}); err != nil || ran != 1 {
		t.Fatalf("place over concurrent database returned %v (ran=%d)", err, ran)
	}
	if got := walCount(t, reader); got != 1 {
		t.Fatalf("open connection read %d rows after restore; expected 1", got)
	}
	after, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(made, after) {
		t.Fatal("staged copy replaced concurrently created database instead of overwriting pages")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("place left staging files: %v", left)
	}
}

// TestRestoreStagesAgainWhatTheStepBeforeWrote verifies changes written to src by the pre-restore hook are re-staged before rename.
func TestRestoreStagesAgainWhatTheStepBeforeWrote(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	missing, garbage := filepath.Join(dir, "new", "state.db"), filepath.Join(dir, "state.db")
	writeFiles(t, map[string]string{garbage: strings.Repeat("not a database ", 300)})
	for _, live := range []string{missing, garbage} {
		ran := 0
		err := RestoreWith(ctx, snapshot, live, time.Second, func() error {
			ran++
			conn, release := walConnect(t, snapshot, "_pragma=busy_timeout(5000)")
			defer release()
			_, err := conn.ExecContext(ctx, "INSERT INTO rows VALUES (2, 'late')")
			return err
		})
		if err != nil || ran != 1 {
			t.Fatalf("RestoreWith to %s returned %v (ran=%d)", live, err, ran)
		}
		if got, want := copyCount(t, live), copyCount(t, snapshot); got != want {
			t.Fatalf("restored %s row count = %d; snapshot has %d", live, got, want)
		}
		if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
			t.Fatalf("RestoreWith to %s left staging files: %v", live, left)
		}
	}
}

// TestRestoreLooksForHoldersAgainBeforeTheSwap verifies replace re-checks open handles inside the FirstOpen lock before renaming.
func TestRestoreLooksForHoldersAgainBeforeTheSwap(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300)})
	before := mustDigest(t, live)
	var held *os.File
	defer func() {
		if held != nil {
			held.Close()
		}
	}()
	if err := RestoreWith(ctx, snapshot, live, time.Second, func() error {
		var err error
		held, err = os.Open(live)
		return err
	}); err == nil {
		t.Fatal("RestoreWith replaced a file opened during the pre-restore hook")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("refused RestoreWith modified file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("refused RestoreWith left staging files: %v", left)
	}
}

// TestWriteAheadReadsTheVersionByte verifies writeAhead detects WAL mode from header byte 18 even with a zeroed magic string.
func TestWriteAheadReadsTheVersionByte(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	logged, rollback := filepath.Join(dir, "logged.db"), filepath.Join(dir, "rollback.db")
	copyDatabase(t, logged, "wal", 1)
	copyDatabase(t, rollback, "delete", 1)
	data, err := os.ReadFile(logged)
	if err != nil {
		t.Fatal(err)
	}
	copy(data, make([]byte, len(headerMagic)))
	if err := os.WriteFile(logged, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{logged: true, rollback: false} {
		if _, ok := headerOf(path, 19); !ok {
			want = false
		}
		conn, release := walConnect(t, path, "mode=ro&_pragma=busy_timeout(0)")
		got, err := writeAhead(ctx, conn, path, time.Second)
		release()
		if err != nil || got != want {
			t.Fatalf("writeAhead(%s) = (%v, %v); expected %v", filepath.Base(path), got, err, want)
		}
	}
}
