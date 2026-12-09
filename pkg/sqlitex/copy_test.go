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

// copyFolders names the folders the copy and restore cases put their databases in, names that a file: URI gives a meaning of its own
// included
var copyFolders = []string{"plain", "x#y", "x%23y", "x y"}

// writeFiles writes each file with its text
func writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// copyDatabase makes a database at path that keeps the journal mode, wal or delete, with rows rows of 1000 bytes each in the rows table,
// numbered from 1, and closes it
func copyDatabase(t *testing.T, path, mode string, rows int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	conn, release := walConnect(t, path, "_pragma=busy_timeout(5000)")
	defer release()
	var got string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode="+mode).Scan(&got); err != nil || got != mode {
		t.Fatalf("The journal mode of %s is %q: %v", path, got, err)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER, body TEXT)")
	if _, err := conn.ExecContext(context.Background(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO rows SELECT i, hex(zeroblob(500)) FROM n`, rows); err != nil {
		t.Fatalf("Filling %s failed: %v", path, err)
	}
}

// copyCount returns the rows in the rows table of the database at path, read on a connection that can't write
func copyCount(t *testing.T, path string) int {
	t.Helper()
	conn, release := walConnect(t, path, "mode=ro&_pragma=busy_timeout(5000)")
	defer release()
	return walCount(t, conn)
}

// copyIntact fails the test unless Check finds the database at path Good with its integrity check
func copyIntact(t *testing.T, path string) {
	t.Helper()
	if verdict := Check(context.Background(), path, true, true, 0); verdict.Valid != Good {
		t.Fatalf("The copy %s is not intact: %s", path, verdict.Message)
	}
}

// copyBackup makes the file dst, opens a connection that can't write to the database at src, runs begin on it when set, then starts an
// online backup of it into dst and runs drive on the backup. The connection stays open until drive returned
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

// copyStaged lists the names in dir that a restore staged and left behind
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

// restorePair makes, under dir, a live database of five rows that runs a write-ahead log and a snapshot of one row that keeps a rollback
// journal, and returns their paths
func restorePair(t *testing.T, dir string) (string, string) {
	t.Helper()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, live, "wal", 5)
	copyDatabase(t, snapshot, "delete", 1)
	return live, snapshot
}

// The journals of a database are its write-ahead log, its shared memory and its rollback journal, in that order
func TestJournals(t *testing.T) {
	if got := Journals("/x/state.db"); !slices.Equal(got, []string{"/x/state.db-wal", "/x/state.db-shm", "/x/state.db-journal"}) {
		t.Fatalf("the journals are %v", got)
	}
}

// The footprint counts the main file and each journal that is there, and refuses a main file that is not
func TestFootprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	if _, err := Footprint(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing database answered %v", err)
	}
	writeFiles(t, map[string]string{path: "12345", path + "-wal": "123", path + "-journal": "1"})
	if got, err := Footprint(path); err != nil || got != 9 {
		t.Fatalf("the database and two journals take %d: %v", got, err)
	}
}

// A published copy holds every file of the database with its bytes and its time, is written for its owner alone, and leaves no staging
// file behind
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
			t.Fatalf("the copy of %q holds %q: %v", suffix, got, err)
		}
		if _, err := os.Lstat(staging + suffix); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the staging file %q is left: %v", suffix, err)
		}
	}
	if _, err := os.Lstat(dst + "-shm"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a journal the database lacks was published")
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(changed) {
		t.Fatalf("the copy was changed at %s, and the original at %s", info.ModTime(), changed)
	}
	if info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("the copy is open to others: %v", info.Mode().Perm())
	}
}

// A publication that fails removes every staged and every published file, so no copy that looks whole is left
func TestPublishLeavesNothingWhenItFails(t *testing.T) {
	dir := t.TempDir()
	src, staging, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "state.db.staging"), filepath.Join(dir, "state.db.copy")
	writeFiles(t, map[string]string{src: "main", src + "-wal": "log"})
	// A staging name already taken stops the copy of the log after the main file was staged
	writeFiles(t, map[string]string{staging + "-wal": "in the way"})
	if err := Publish(src, staging, dst); err == nil {
		t.Fatal("a publication over a taken staging name succeeded")
	}
	for _, name := range []string{staging, dst, dst + "-wal"} {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is left after the failure: %v", name, err)
		}
	}
	if got, err := os.ReadFile(staging + "-wal"); err != nil || string(got) != "in the way" {
		t.Fatalf("the failure removed a file it did not make: %q, %v", got, err)
	}
}

// A publication whose main file can't take its name after the journals took theirs removes the journals it moved and every staged file,
// so no copy is left whose main file or journals look published, and leaves alone the folder that stood at the name
func TestPublishTakesBackWhatItMovedWhenAMoveFails(t *testing.T) {
	dir := t.TempDir()
	src, staging, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "state.db.backup-staging-1"), filepath.Join(dir, "state.db.copy")
	writeFiles(t, map[string]string{src: "main", src + "-wal": "log", src + "-journal": "journal"})
	// A folder with a file in it at the name of the copy refuses the main file's move, which comes after the journals moved
	if err := os.MkdirAll(filepath.Join(dst, "kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Publish(src, staging, dst); err == nil {
		t.Fatal("a publication whose main file could not take its name succeeded")
	}
	for _, name := range []string{staging, staging + "-wal", staging + "-journal", dst + "-wal", dst + "-journal"} {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is left after the failed move: %v", name, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dst, "kept")); err != nil || !info.IsDir() {
		t.Fatalf("the folder at the name of the copy was changed: %v", err)
	}
	for suffix, text := range map[string]string{"": "main", "-wal": "log", "-journal": "journal"} {
		if got, err := os.ReadFile(src + suffix); err != nil || string(got) != text {
			t.Fatalf("the original %q holds %q after the failure: %v", suffix, got, err)
		}
	}
}

// The digest changes with any byte of the main file or of a journal, and with a byte moved from the end of the main file into a journal
func TestDigestTellsImagesApart(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	writeFiles(t, map[string]string{a: "pages", b: "pages"})
	first, err := Digest(a)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Digest(b); err != nil || second != first {
		t.Fatalf("two equal images digest apart: %v", err)
	}
	writeFiles(t, map[string]string{b + "-wal": "frame"})
	if second, _ := Digest(b); second == first {
		t.Fatal("a write-ahead log left the digest as it was")
	}
	writeFiles(t, map[string]string{a: "pagesf", a + "-wal": "rame", b: "pages", b + "-wal": "frame"})
	if left, _ := Digest(a); left == mustDigest(t, b) {
		t.Fatal("bytes moved between the main file and its log digest alike")
	}
	if _, err := Digest(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("a missing database has a digest")
	}
}

// mustDigest returns the digest of the database at path
func mustDigest(t *testing.T, path string) string {
	t.Helper()
	digest, err := Digest(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// A copy holds every row of the database, passes its integrity check and is made for its owner alone, for a database of either journal
// mode in a folder whose name a file: URI would cut short
func TestCopyMakesAPrivateWholeCopy(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{"wal", "delete"} {
		for _, name := range copyFolders {
			dir := filepath.Join(t.TempDir(), name)
			src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
			copyDatabase(t, src, mode, 3000)
			if err := Copy(ctx, src, dst, time.Second); err != nil {
				t.Fatalf("the copy of a %s database in %q failed: %v", mode, name, err)
			}
			if got := copyCount(t, dst); got != 3000 {
				t.Fatalf("the copy of a %s database in %q holds %d rows", mode, name, got)
			}
			copyIntact(t, dst)
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if os.PathSeparator == '/' && info.Mode().Perm() != 0o600 {
				t.Fatalf("the copy of a %s database is made %v", mode, info.Mode().Perm())
			}
		}
	}
}

// A copy of a database that is not there fails and leaves no file at its name
func TestCopyOfAMissingDatabaseLeavesNoCopy(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "copy.db")
	if err := Copy(t.Context(), filepath.Join(dir, "state.db"), dst, time.Second); err == nil {
		t.Fatal("a copy of a missing database succeeded")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the failed copy left %s: %v", dst, err)
	}
}

// A copy never writes over a file that is at its name, and never removes it
func TestCopyRefusesATakenName(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 1)
	writeFiles(t, map[string]string{dst: "kept"})
	if err := Copy(t.Context(), src, dst, time.Second); err == nil {
		t.Fatal("a copy over a taken name succeeded")
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "kept" {
		t.Fatalf("the file at the copy's name holds %q: %v", got, err)
	}
}

// A copy of a database another connection holds alone waits up to its wait and then fails, leaving nothing at its name, and goes through
// once the connection lets the database go
func TestCopyGivesUpOnADatabaseHeldAlone(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "delete", 10)
	holder, release := walConnect(t, src, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, holder, "BEGIN EXCLUSIVE")
	if err := Copy(ctx, src, dst, 200*time.Millisecond); err == nil || !strings.Contains(err.Error(), "stayed busy") {
		t.Fatalf("a copy of a database held alone answered %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the copy that gave up left %s: %v", dst, err)
	}
	walExec(t, holder, "ROLLBACK")
	if err := Copy(ctx, src, dst, 200*time.Millisecond); err != nil {
		t.Fatalf("the copy failed after the holder let go: %v", err)
	}
	if got := copyCount(t, dst); got != 10 {
		t.Fatalf("the copy holds %d rows", got)
	}
}

// A copy of a write-ahead log database reads one snapshot: a write another connection commits between two of its steps neither shows in
// the copy nor starts it over
func TestLoggedCopyReadsOneSnapshot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "copy.db")
	copyDatabase(t, src, "wal", 3000)
	writer, release := walConnect(t, src, "_pragma=busy_timeout(5000)")
	defer release()
	// The read the pin begins ends when the source connection closes, once the backup is through
	err := copyBackup(t, src, dst, func(conn *sql.Conn) error {
		return pin(ctx, conn, src, time.Second)
	}, func(b *sqlite.Backup) error {
		more, err := b.Step(firstStep)
		if left := b.Remaining(); err != nil || !more || left <= 0 {
			b.Finish()
			return fmt.Errorf("the first step answered %v, %v with %d pages left", more, err, left)
		}
		if _, err := writer.ExecContext(ctx, "INSERT INTO rows SELECT n + 3000, body FROM rows WHERE n <= 500"); err != nil {
			b.Finish()
			return fmt.Errorf("the writer could not commit while the copy read: %w", err)
		}
		return run(ctx, b, time.Second, busyPause, pace.batch, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := copyCount(t, dst); got != 3000 {
		t.Fatalf("the copy holds %d rows, and the snapshot it began on held 3000", got)
	}
	copyIntact(t, dst)
	if got := walCount(t, writer); got != 3500 {
		t.Fatalf("the database holds %d rows after the write", got)
	}
}

// A copy of a write-ahead log database finishes while another connection writes it all the time, and the copy is intact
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
		t.Fatalf("the writer failed while the copy ran: %v", failed)
	}
	if err != nil {
		t.Fatalf("the copy under a writer failed: %v", err)
	}
	copyIntact(t, dst)
	if got := copyCount(t, dst); got < 2000 {
		t.Fatalf("the copy holds %d rows", got)
	}
}

// A copy of a rollback journal database holds no read lock between two steps, so a writer that waits for nobody commits there, and the
// copy SQLite starts over then ends intact with the write in it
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
			return fmt.Errorf("the first step answered %v, %v", more, err)
		}
		if _, err := writer.ExecContext(ctx, "INSERT INTO rows VALUES (3001, 'live')"); err != nil {
			b.Finish()
			return fmt.Errorf("the writer could not commit between two steps: %w", err)
		}
		return stepped(ctx, src, b, time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	copyIntact(t, dst)
	if got := copyCount(t, dst); got != 3001 {
		t.Fatalf("the copy holds %d rows, and the database 3001", got)
	}
}

// A copy whose context ended stops before its first step and leaves nothing at its name, and a copy in steps stops within one step of
// its context ending
func TestCopyStopsWithinOneStepOfItsContext(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src := filepath.Join(dir, "state.db")
	copyDatabase(t, src, "wal", 3000)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	dst := filepath.Join(dir, "copy.db")
	if err := Copy(ended, src, dst, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("a copy with an ended context answered %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stopped copy left %s: %v", dst, err)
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
		t.Fatalf("a copy whose context ended during its second step answered %v after %d steps", err, calls)
	}
}

// A restore writes the snapshot's pages into the live file in place: a connection held open on it reads the restored rows, the file
// keeps its identity and takes the snapshot's permissions, in a folder whose name a file: URI would cut short
func TestRestoreWritesThePagesInPlace(t *testing.T) {
	ctx := t.Context()
	for _, name := range copyFolders {
		live, snapshot := restorePair(t, filepath.Join(t.TempDir(), name))
		if err := os.Chmod(snapshot, 0o640); err != nil {
			t.Fatal(err)
		}
		reader, release := walConnect(t, live, "_pragma=busy_timeout(5000)")
		if got := walCount(t, reader); got != 5 {
			t.Fatalf("the live database holds %d rows", got)
		}
		before, err := os.Stat(live)
		if err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, snapshot, live, 5*time.Second); err != nil {
			t.Fatalf("the restore in %q failed: %v", name, err)
		}
		if got := walCount(t, reader); got != 1 {
			t.Fatalf("the connection held open reads %d rows after the restore", got)
		}
		release()
		after, err := os.Stat(live)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) {
			t.Fatal("the restore replaced the file in place of writing its pages")
		}
		if os.PathSeparator == '/' && after.Mode().Perm() != 0o640 {
			t.Fatalf("the restored file is %v, and the snapshot 0640", after.Mode().Perm())
		}
		if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
			t.Fatalf("the restore left %v", left)
		}
	}
}

// A snapshot that fails its check, or is not there, is never restored, and the live file stays byte for byte as it was
func TestRestoreRefusesASnapshotThatFailsItsCheck(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, _ := restorePair(t, dir)
	zeroed := filepath.Join(dir, "zeroed.db")
	writeFiles(t, map[string]string{zeroed: strings.Repeat("\x00", 4096)})
	before := mustDigest(t, live)
	if err := Restore(ctx, zeroed, live, time.Second); err == nil || !strings.Contains(err.Error(), "did not pass its check") {
		t.Fatalf("a restore of a zeroed snapshot answered %v", err)
	}
	if err := RestoreWith(ctx, filepath.Join(dir, "missing.db"), live, time.Second, func() error { return nil }); err == nil {
		t.Fatal("a restore of a missing snapshot succeeded")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("a refused restore changed the live database")
	}
}

// The step before a restore runs once, while the restore holds the write lock of the live file and no page has landed: a writer that waits
// for nobody is refused, and a reader still reads the rows from before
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
			return fmt.Errorf("a writer was not held off during the step before: %v", err)
		}
		var rows int
		if err := other.QueryRowContext(ctx, "SELECT COUNT(*) FROM rows").Scan(&rows); err != nil || rows != 5 {
			return fmt.Errorf("the live database read %d rows during the step before: %v", rows, err)
		}
		return nil
	})
	if err != nil || ran != 1 {
		t.Fatalf("the restore answered %v with the step before run %d times", err, ran)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("the restored database holds %d rows", got)
	}
}

// A step before that fails stops the restore with an *Unpublished that wraps the failure, and the live file stays as it was
func TestRestoreStopsWhenTheStepBeforeFails(t *testing.T) {
	ctx := t.Context()
	live, snapshot := restorePair(t, t.TempDir())
	failure := errors.New("the undo copy could not be made")
	ran := 0
	err := RestoreWith(ctx, snapshot, live, time.Second, func() error {
		ran++
		return failure
	})
	var unpublished *Unpublished
	if !errors.As(err, &unpublished) || !errors.Is(err, failure) || ran != 1 {
		t.Fatalf("a restore whose step before failed answered %v after %d runs", err, ran)
	}
	if got := copyCount(t, live); got != 5 {
		t.Fatalf("the live database holds %d rows after the refused restore", got)
	}
}

// A snapshot of one page holds no table: with a step before it is refused before anything runs, and without one it is restored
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
		t.Fatalf("a restore of an empty snapshot with a step before answered %v after %d runs", err, ran)
	}
	if got := copyCount(t, live); got != 5 {
		t.Fatalf("the live database holds %d rows after the refused restore", got)
	}
	if err := Restore(ctx, empty, live, time.Second); err != nil {
		t.Fatalf("a restore of an empty snapshot without a step before failed: %v", err)
	}
	reader, release := walConnect(t, live, "mode=ro")
	defer release()
	var tables int
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("the restored database holds %d tables: %v", tables, err)
	}
}

// A database that is not there is made from a checked copy of the snapshot, with the step before run once before it takes its name, the
// snapshot's permissions, and no staging file left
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
			return fmt.Errorf("the database took its name before the step before ran: %v", err)
		}
		return nil
	})
	if err != nil || ran != 1 {
		t.Fatalf("the restore of a missing database answered %v after %d runs", err, ran)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("the placed database holds %d rows", got)
	}
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if os.PathSeparator == '/' && info.Mode().Perm() != 0o640 {
		t.Fatalf("the placed database is %v, and the snapshot 0640", info.Mode().Perm())
	}
	if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
		t.Fatalf("the restore left %v", left)
	}
}

// A file that holds no database is replaced by a checked copy of the snapshot, the log left beside it goes, and no staging file is left
func TestRestoreReplacesAFileThatHoldsNoDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	copyDatabase(t, snapshot, "delete", 1)
	writeFiles(t, map[string]string{live: strings.Repeat("not a database ", 300), live + "-wal": "a log of the database before"})
	if err := Restore(ctx, snapshot, live, time.Second); err != nil {
		t.Fatalf("the restore over a file that holds no database failed: %v", err)
	}
	if _, err := os.Lstat(live + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the log of the replaced database is left: %v", err)
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("the replaced database holds %d rows", got)
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("the restore left %v", left)
	}
}

// A file this process holds open is never replaced, so it stays byte for byte as it was, and no staging file is left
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
		t.Fatal("a restore replaced a file this process holds open")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("the refused restore changed the file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("the refused restore left %v", left)
	}
}

// The copies stopped restores staged beside a database go once they went unchanged for long enough, with their journals, while a fresh
// copy, a copy of this process and a file of another shape stay
func TestReclaimRemovesWhatStoppedRestoresLeft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	other := strconv.Itoa(os.Getpid() + 1)
	stale := filepath.Join(dir, ".state.db."+other+".k3.restore")
	fresh := filepath.Join(dir, ".state.db."+other+".k4.restore")
	own := filepath.Join(dir, ".state.db."+strconv.Itoa(os.Getpid())+".k5.restore")
	shaped := filepath.Join(dir, ".state.db.12-3.restore")
	writeFiles(t, map[string]string{stale: "copy", stale + "-journal": "journal", fresh: "copy", own: "copy", shaped: "copy"})
	old := time.Now().Add(-3 * time.Hour)
	for _, name := range []string{stale, stale + "-journal", own, shaped} {
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	reclaim(path)
	for name, kept := range map[string]bool{stale: false, stale + "-journal": false, fresh: true, own: true, shaped: true} {
		_, err := os.Lstat(name)
		if there := err == nil; there != kept {
			t.Fatalf("%s is there: %v, and should be: %v", filepath.Base(name), there, kept)
		}
	}
}

// A restore over a database whose committed rows lie only in a log that a killed writer left beside it, with no connection open, serves
// the snapshot's rows, and once its connection closed no journal is left beside the file (upstream
// test_restore_helper_serves_snapshot_rows_over_a_hot_wal)
func TestRestoreServesTheSnapshotOverAHotLog(t *testing.T) {
	ctx := t.Context()
	main, log := checkLogged(t, filepath.Join(t.TempDir(), "state.db"))
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "state.db"), filepath.Join(dir, "snapshots", "state.db")
	writeFiles(t, map[string]string{live: string(main), live + "-wal": string(log)})
	copyDatabase(t, snapshot, "delete", 1)
	if err := Restore(ctx, snapshot, live, 5*time.Second); err != nil {
		t.Fatalf("the restore over a hot log failed: %v", err)
	}
	for _, journal := range Journals(live) {
		if _, err := os.Lstat(journal); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is left after the restore: %v", filepath.Base(journal), err)
		}
	}
	if got := copyCount(t, live); got != 1 {
		t.Fatalf("the restored database holds %d rows, and the snapshot 1", got)
	}
}

// A snapshot SQLite can't read at the moment, because another connection holds it alone, is not restored: the answer says to try again,
// and the live database stays byte for byte as it was (upstream test_snapshot_unverifiable_at_restore_time_says_why)
func TestRestoreRefusesASnapshotThatCantBeCheckedNow(t *testing.T) {
	ctx := t.Context()
	live, snapshot := restorePair(t, t.TempDir())
	holder, release := walConnect(t, snapshot, "_pragma=busy_timeout(0)")
	defer release()
	walExec(t, holder, "BEGIN EXCLUSIVE")
	defer walExec(t, holder, "ROLLBACK")
	before := mustDigest(t, live)
	if err := Restore(ctx, snapshot, live, time.Second); err == nil || !strings.Contains(err.Error(), "can't be checked at the moment") {
		t.Fatalf("a restore of a snapshot held alone answered %v", err)
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("a refused restore changed the live database")
	}
}

// A copy of a rollback journal database that another connection writes all the time ends: each write between two steps starts it over,
// and after a bounded number of starts it is taken whole when that holds the writer up for a moment at most, or refused, leaving nothing
// at its name. The writer, which reads the whole table between its writes, never fails (upstream
// test_a_rollback_journal_snapshot_lets_a_live_writer_commit_between_steps)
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
		t.Fatalf("the writer failed while the copy ran: %v", failed)
	}
	switch {
	case bounded.Err() != nil:
		t.Fatalf("the copy under a writer never ended: %v", err)
	case err != nil:
		if _, left := os.Lstat(dst); !errors.Is(left, fs.ErrNotExist) {
			t.Fatalf("the refused copy (%v) left %s: %v", err, dst, left)
		}
	default:
		copyIntact(t, dst)
		if got := copyCount(t, dst); got < 2000 {
			t.Fatalf("the copy holds %d rows", got)
		}
	}
}

// A copy staged for a database that was not there takes no name another opener made a database at meanwhile: the snapshot's pages go into
// that database in place, so a connection held open on it reads them and the file keeps its identity, and the step before runs once,
// right before they land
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
		t.Fatalf("the copy over a database made meanwhile answered %v with the step before run %d times", err, ran)
	}
	if got := walCount(t, reader); got != 1 {
		t.Fatalf("the connection held open reads %d rows after the restore", got)
	}
	after, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(made, after) {
		t.Fatal("the staged copy took the name of the database made meanwhile")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("the restore left %v", left)
	}
}

// A step before that writes into the snapshot while the copy staged from it waits for its name has the copy staged again, so what it
// wrote lands too, both where the database was not there and where the file held no database, and no staged copy is left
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
			t.Fatalf("the restore to %s answered %v with the step before run %d times", live, err, ran)
		}
		if got, want := copyCount(t, live), copyCount(t, snapshot); got != want {
			t.Fatalf("the restored %s holds %d rows, and the snapshot %d after the step before wrote one", live, got, want)
		}
		if left := copyStaged(t, filepath.Dir(live)); len(left) > 0 {
			t.Fatalf("the restore to %s left %v", live, left)
		}
	}
}

// A file this process opens while the copy staged for it waits for its name is not replaced either, because the holders are looked for
// again right before the swap: it stays byte for byte as it was, and no staged copy is left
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
		t.Fatal("a restore replaced a file this process opened right before the swap")
	}
	if after := mustDigest(t, live); after != before {
		t.Fatal("the refused restore changed the file")
	}
	if left := copyStaged(t, dir); len(left) > 0 {
		t.Fatalf("the refused restore left %v", left)
	}
}

// The version byte of the header alone tells a write-ahead log database, so a main file whose first bytes a crash zeroed is copied from one
// snapshot too, and a rollback journal database is not one. Where the header can't be read without SQLite, SQLite decides, and it reads
// no database in the zeroed file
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
			t.Fatalf("%s keeps a write-ahead log: %v, %v, and should: %v", filepath.Base(path), got, err, want)
		}
	}
}
