package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// walLocking returns how the guard locks on this system: "ofd" on Linux, "flock" on macOS and the BSDs, "handle" on Windows, and an
// empty string where the guard has no lock
func walLocking() string {
	switch runtime.GOOS {
	case "linux", "android":
		return "ofd"
	case "darwin", "ios", "freebsd", "netbsd", "openbsd", "dragonfly":
		return "flock"
	case "windows":
		return "handle"
	}
	return ""
}

// walRecordLocks reports whether SQLite keeps its database lock as a POSIX record lock here, the lock a stray close drops
func walRecordLocks() bool { return walLocking() != "handle" && !sqlite.OFDLockingEnabled() }

// walShared is the range that every connection reading the database locks shared and that a process closing the database must lock
// alone before it removes the log. SQLite's file layers place it two bytes past the lock page at 0x40000000, 510 bytes long
var walShared = guardSpan{start: 0x40000002, length: 510}

// walDeadMan is the dead-man byte, which SQLite's file layers place at offset 128 in the shared memory. Every process using the log keeps
// it locked shared
var walDeadMan = guardSpan{start: 128, length: 1}

// walGuarded returns the files Hold must guard for the database at path on this system, each with its range. Linux guards the database
// and its shared memory, and leaves the database to SQLite when the driver takes open file description locks for databases. macOS and
// the BSDs guard the database only. Windows guards both files
func walGuarded(t *testing.T, path string) map[guardFile]guardSpan {
	t.Helper()
	want := map[guardFile]guardSpan{}
	if !sqlite.OFDLockingEnabled() {
		want[walIdentity(t, path)] = walShared
	}
	if walLocking() != "flock" {
		want[walIdentity(t, path+"-shm")] = walDeadMan
	}
	return want
}

// walConnect opens one connection to the database at path through the package helpers, with the query given
func walConnect(t *testing.T, path, query string) (*sql.Conn, func()) {
	t.Helper()
	addr, err := URI(path, query)
	if err != nil {
		t.Fatalf("The URI for %s failed: %v", path, err)
	}
	conn, release, err := open(context.Background(), addr)
	if err != nil {
		t.Fatalf("Opening %s failed: %v", path, err)
	}
	return conn, release
}

// walDatabase makes a database at path that runs a write-ahead log, with one committed row in the rows table, and returns the connection
// that made it
func walDatabase(t *testing.T, path string) (*sql.Conn, func()) {
	t.Helper()
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	var mode string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		release()
		t.Fatalf("Switching %s to a write-ahead log gave mode %q and error %v", path, mode, err)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER)")
	walExec(t, conn, "INSERT INTO rows VALUES (1)")
	return conn, release
}

// walExec runs one statement on the connection
func walExec(t *testing.T, conn *sql.Conn, statement string) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), statement); err != nil {
		t.Fatalf("The statement %q failed: %v", statement, err)
	}
}

// walCount returns the number of rows in the rows table, read through the connection
func walCount(t *testing.T, conn *sql.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM rows").Scan(&n); err != nil {
		t.Fatalf("Counting the rows failed: %v", err)
	}
	return n
}

// walExists reports whether a file is at path
func walExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// walIdentity identifies the file at path, failing the test when it is missing
func walIdentity(t *testing.T, path string) guardFile {
	t.Helper()
	file, ok := guardStat(path)
	if !ok {
		t.Fatalf("The file %s could not be identified", path)
	}
	return file
}

// walFree reports whether a process closing the database could take it alone at this moment and remove the log
func walFree(t *testing.T, path string) bool {
	t.Helper()
	free, err := guardFree(path, walShared)
	if err != nil {
		t.Fatalf("Asking for the database range in %s failed: %v", path, err)
	}
	return free
}

// walStray opens and closes each file like a stray probe or plugin. Each close drops every POSIX lock this process has on the file
func walStray(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("Opening %s for the stray close failed: %v", path, err)
		}
		f.Close()
	}
}

// walHandles returns how many handles in this process guard the file, and whether the file has a count at all
func walHandles(file guardFile) (int, bool) {
	guarding.Lock()
	defer guarding.Unlock()
	n, counted := guarding.handles[file]
	return n, counted
}

// walHeld returns a copy of the files the guard has locked, with the range in each
func walHeld(g *Guard) map[guardFile]guardSpan {
	guarding.Lock()
	defer guarding.Unlock()
	return maps.Clone(g.held)
}

// walGuardable reports whether this system has the guard lock. Linux learns that from the kernel's answer to the first open file
// description lock, so on Linux walGuardable first holds and releases a scratch database. A kernel or a file system without that lock
// turns the guard off there. On a system without the guard lock, walGuardable checks that Hold leaves the guard empty and that the
// descriptor listing reports false where the system has no listing, so the case still runs there
func walGuardable(t *testing.T, path string) bool {
	t.Helper()
	if walLocking() == "ofd" && Guarded() {
		scratch := filepath.Join(t.TempDir(), "scratch.db")
		_, release := walDatabase(t, scratch)
		g, _ := Hold(scratch, nil)
		g.Release()
		release()
	}
	if Guarded() {
		return true
	}
	g, err := Hold(path, nil)
	if err != nil || g.Held() {
		t.Fatalf("Hold on a system without the guard lock returned held=%v and error %v, want held=false and a nil error", g.Held(), err)
	}
	if _, ok := OwnDescriptors(); ok && walLocking() == "" {
		t.Fatal("OwnDescriptors listed descriptors on a system that has no descriptor listing")
	}
	return false
}

func TestGuardKeepsTheLogThroughAStrayClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walDatabase(t, path)
	t.Cleanup(release)
	if !walGuardable(t, path) {
		return
	}
	wal, shm := walIdentity(t, path+"-wal"), walIdentity(t, path+"-shm")
	walStray(t, path, path+"-shm")
	if free := walFree(t, path); free != walRecordLocks() {
		t.Fatalf("Without the guard a stray close left the database free=%v, want %v", free, walRecordLocks())
	}
	want := walGuarded(t, path)
	g, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	if !g.Held() {
		t.Fatal("Hold left the guard empty on a database that runs a write-ahead log")
	}
	if held := walHeld(g); !maps.Equal(held, want) {
		t.Fatalf("Hold guarded %v on a database that runs a write-ahead log, want %v", held, want)
	}
	walStray(t, path, path+"-shm")
	sibling, closeSibling := walConnect(t, path, "_pragma=busy_timeout(0)")
	if n := walCount(t, sibling); n != 1 {
		t.Fatalf("The sibling connection read %d rows, want 1", n)
	}
	closeSibling()
	if walFree(t, path) {
		t.Fatal("After a stray close the guarded database was free for a closing process to take and remove the log")
	}
	if now, ok := guardStat(path + "-wal"); !ok || now != wal {
		t.Fatalf("The write-ahead log changed under the guard: present=%v, same file=%v", ok, now == wal)
	}
	if now, ok := guardStat(path + "-shm"); !ok || now != shm {
		t.Fatalf("The shared memory changed under the guard: present=%v, same file=%v", ok, now == shm)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, conn); n != 2 {
		t.Fatalf("The guarded connection read %d rows after its write, want 2", n)
	}
}

func TestGuardLastReleaseUnlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	_, release := walDatabase(t, path)
	t.Cleanup(release)
	if !walGuardable(t, path) {
		return
	}
	want := walGuarded(t, path)
	first, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("The first Hold failed: %v", err)
	}
	t.Cleanup(func() { first.Release() })
	if held := walHeld(first); !maps.Equal(held, want) {
		t.Fatalf("The first Hold guarded %v, want %v", held, want)
	}
	second, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("The second Hold failed: %v", err)
	}
	t.Cleanup(func() { second.Release() })
	if first, err = Hold(path, first); err != nil {
		t.Fatalf("Holding the first guard again failed: %v", err)
	}
	for file := range want {
		if n, _ := walHandles(file); n != 2 {
			t.Fatalf("Two guards and a repeated Hold counted %d handles on a guarded file, want 2", n)
		}
	}
	if err := first.Release(); err != nil {
		t.Fatalf("The first Release failed: %v", err)
	}
	for file := range want {
		if n, _ := walHandles(file); n != 1 {
			t.Fatalf("After one of two guards released, a guarded file counted %d handles, want 1", n)
		}
	}
	walStray(t, path, path+"-shm")
	if walFree(t, path) {
		t.Fatal("The database was free while one guard was still in place")
	}
	release()
	if logged, mapped := walExists(path+"-wal"), walExists(path+"-shm"); !logged || !mapped {
		t.Fatalf("The last connection closed while a guard was still in place and left the log present=%v and the shared memory "+
			"present=%v, want both present", logged, mapped)
	}
	if err := second.Release(); err != nil {
		t.Fatalf("The last Release failed: %v", err)
	}
	for file := range want {
		if n, counted := walHandles(file); counted {
			t.Fatalf("After the last Release a guarded file still counted %d handles", n)
		}
	}
	reopened, closeReopened := walConnect(t, path, "_pragma=busy_timeout(0)")
	if n := walCount(t, reopened); n != 1 {
		t.Fatalf("The reopened connection read %d rows, want 1", n)
	}
	closeReopened()
	if walExists(path+"-wal") || walExists(path+"-shm") {
		t.Fatal("After the last Release a closing connection left the log or the shared memory in place")
	}
}

func TestGuardSkipsANumberReusedForAnotherFile(t *testing.T) {
	dir := t.TempDir()
	if !walGuardable(t, filepath.Join(dir, "state.db")) {
		return
	}
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte(path), 0o600); err != nil {
			t.Fatalf("Writing %s failed: %v", path, err)
		}
	}
	firstFile, secondFile := walIdentity(t, first), walIdentity(t, second)
	opened, err := os.Open(first)
	if err != nil {
		t.Fatalf("Opening %s failed: %v", first, err)
	}
	fd := int(opened.Fd())
	listing := []Descriptor{{FD: fd, Dev: firstFile.dev, Ino: firstFile.ino}}
	if got := guardMatching(listing, firstFile); !slices.Equal(got, []int{fd}) {
		t.Fatalf("guardMatching returned %v for a descriptor open on the file, want [%d]", got, fd)
	}
	opened.Close()
	reused, err := os.Open(second)
	if err != nil {
		t.Fatalf("Opening %s failed: %v", second, err)
	}
	defer reused.Close()
	// The listing was taken while the number referred to the first file. The number now refers to the second file
	stale := []Descriptor{{FD: int(reused.Fd()), Dev: firstFile.dev, Ino: firstFile.ino}}
	if guardStill(int(reused.Fd()), firstFile) {
		t.Fatal("guardStill matched a descriptor that refers to another file")
	}
	if got := guardMatching(stale, firstFile); len(got) != 0 {
		t.Fatalf("guardMatching kept %v, a number that refers to another file since the listing", got)
	}
	if got := guardMatching(stale, secondFile); len(got) != 0 {
		t.Fatalf("guardMatching took %v for the second file from an entry that names the first", got)
	}
	database := filepath.Join(dir, "state.db")
	_, release := walDatabase(t, database)
	t.Cleanup(release)
	g, err := Hold(database, nil)
	if err != nil {
		t.Fatalf("Hold failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	if free, err := guardFree(second, walShared); err != nil || !free {
		t.Fatalf("Hold locked a file opened beside the database: free=%v, error %v", free, err)
	}
	if err := g.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if !guardStill(int(reused.Fd()), secondFile) {
		t.Fatal("Release changed the descriptor open on the second file")
	}
}

func TestGuardFollowsTheWriterThroughCloseAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	_, release := walDatabase(t, path)
	t.Cleanup(release)
	if !walGuardable(t, path) {
		return
	}
	g, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	walStray(t, path, path+"-shm")
	if walFree(t, path) {
		t.Fatal("The guarded writer was free for a closing process after a stray close")
	}
	if err := g.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if walFree(t, path) {
		t.Fatal("Between Release and its close the writer was left without a lock")
	}
	release()
	if walExists(path+"-wal") || walExists(path+"-shm") {
		t.Fatal("The close after Release left the log or the shared memory in place")
	}
	reopened, closeReopened := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeReopened)
	walExec(t, reopened, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, reopened); n != 2 {
		t.Fatalf("The reopened writer read %d rows, want 2", n)
	}
	again, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold for the reopened writer failed: %v", err)
	}
	t.Cleanup(func() { again.Release() })
	if !again.Held() {
		t.Fatal("Hold left the guard empty for the reopened writer")
	}
	if held, want := walHeld(again), walGuarded(t, path); !maps.Equal(held, want) {
		t.Fatalf("Hold guarded %v for the reopened writer, want %v", held, want)
	}
	walStray(t, path, path+"-shm")
	if walFree(t, path) {
		t.Fatal("The reopened writer was free for a closing process after a stray close")
	}
}

func TestGuardLeavesARollbackJournalAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(release)
	walExec(t, conn, "CREATE TABLE rows (n INTEGER)")
	walExec(t, conn, "INSERT INTO rows VALUES (1)")
	var mode string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("The new database runs journal mode %q with error %v, want delete", mode, err)
	}
	if !walGuardable(t, path) {
		return
	}
	g, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold on a rollback journal database failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	if g.Held() {
		t.Fatal("Hold locked a database that keeps a rollback journal")
	}
	if n, counted := walHandles(walIdentity(t, path)); counted {
		t.Fatalf("A rollback journal database counted %d guard handles", n)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, conn); n != 2 {
		t.Fatalf("The commit after Hold left %d rows, want 2", n)
	}
}

func TestOwnDescriptorsListsOpenFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listed")
	if err := os.WriteFile(path, []byte("listed"), 0o600); err != nil {
		t.Fatalf("Writing %s failed: %v", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Opening %s failed: %v", path, err)
	}
	own, ok := OwnDescriptors()
	if listing := walLocking() == "ofd" || walLocking() == "flock"; ok != listing {
		f.Close()
		t.Fatalf("OwnDescriptors reported a listing=%v, want %v", ok, listing)
	}
	if !ok {
		f.Close()
		return
	}
	file := walIdentity(t, path)
	want := Descriptor{FD: int(f.Fd()), Dev: file.dev, Ino: file.ino}
	if !slices.Contains(own, want) {
		f.Close()
		t.Fatalf("OwnDescriptors left out %+v, a descriptor this test opened", want)
	}
	f.Close()
	own, _ = OwnDescriptors()
	if i := slices.IndexFunc(own, func(d Descriptor) bool { return d.on(file) }); i >= 0 {
		t.Fatalf("OwnDescriptors listed %+v after this test closed the only descriptor on the file", own[i])
	}
}

func TestExclusiveRepairsThroughOneConnection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	_, release := walDatabase(t, path)
	release()
	ex, err := Exclusive(ctx, path)
	if err != nil {
		t.Fatalf("Exclusive on a free database failed: %v", err)
	}
	t.Cleanup(ex.Release)
	if n := walCount(t, ex.Conn()); n != 1 {
		t.Fatalf("The exclusive connection read %d rows, want 1", n)
	}
	walExec(t, ex.Conn(), "CREATE TABLE filler (x BLOB)")
	walExec(t, ex.Conn(), "INSERT INTO filler VALUES (zeroblob(65536))")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Reading the database size failed: %v", err)
	}
	if err := ex.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint failed: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Reading the database size failed: %v", err)
	}
	if after.Size() <= before.Size()+65536 {
		t.Fatalf("Checkpoint left the new pages in the log: the database file grew from %d to %d bytes", before.Size(), after.Size())
	}
	snapshot := filepath.Join(dir, "snapshot.db")
	if err := ex.Snapshot(ctx, snapshot, time.Second); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	copied, closeCopied := walConnect(t, snapshot, "_pragma=busy_timeout(0)")
	var blobs int
	if err := copied.QueryRowContext(ctx, "SELECT COUNT(*) FROM filler").Scan(&blobs); err != nil || blobs != 1 {
		closeCopied()
		t.Fatalf("The snapshot has %d filler rows with error %v, want 1", blobs, err)
	}
	if n := walCount(t, copied); n != 1 {
		closeCopied()
		t.Fatalf("The snapshot has %d rows, want 1", n)
	}
	closeCopied()
	source := filepath.Join(dir, "source.db")
	src, closeSrc := walConnect(t, source, "_pragma=busy_timeout(0)")
	walExec(t, src, "CREATE TABLE rows (n INTEGER)")
	walExec(t, src, "INSERT INTO rows VALUES (10), (20), (30)")
	closeSrc()
	if err := ex.Promote(ctx, source, time.Second); err != nil {
		t.Fatalf("Promote failed: %v", err)
	}
	var count, sum int
	err = ex.Conn().QueryRowContext(ctx, "SELECT COUNT(*), SUM(n) FROM rows").Scan(&count, &sum)
	if err != nil || count != 3 || sum != 60 {
		t.Fatalf("After Promote the database has %d rows adding up to %d with error %v, want 3 rows adding up to 60", count, sum, err)
	}
	var tables int
	err = ex.Conn().QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'filler'").Scan(&tables)
	if err != nil || tables != 0 {
		t.Fatalf("After Promote the filler table is present=%v with error %v, want absent", tables != 0, err)
	}
	ex.Release()
	writer, closeWriter := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeWriter)
	walExec(t, writer, "INSERT INTO rows VALUES (40)")
	if n := walCount(t, writer); n != 4 {
		t.Fatalf("After Release a writer read %d rows, want 4", n)
	}
}

func TestExclusiveRefusesAHeldDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walDatabase(t, path)
	t.Cleanup(release)
	walExec(t, conn, "BEGIN IMMEDIATE")
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	ex, err := Exclusive(ctx, path)
	var contended *Contended
	if !errors.As(err, &contended) {
		if ex != nil {
			ex.Release()
		}
		t.Fatalf("Exclusive during an open write transaction returned %v, want a *Contended", err)
	}
	var problem *sqlite.Error
	if !errors.As(err, &problem) || !busy(problem) {
		t.Fatalf("The *Contended wraps %v, want the busy error SQLite gave", contended.Err)
	}
	if contended.Path != path {
		t.Fatalf("The *Contended names %s, want %s", contended.Path, path)
	}
	walExec(t, conn, "COMMIT")
	other, closeOther := walConnect(t, path, "_pragma=busy_timeout(0)")
	walExec(t, other, "INSERT INTO rows VALUES (3)")
	closeOther()
	release()
	ex, err = Exclusive(ctx, path)
	if err != nil {
		t.Fatalf("Exclusive after the refused attempt failed: %v", err)
	}
	t.Cleanup(ex.Release)
	writer, closeWriter := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeWriter)
	if _, err := writer.ExecContext(ctx, "INSERT INTO rows VALUES (4)"); !busy(err) {
		t.Fatalf("A writer under Exclusive got %v, want the busy error", err)
	}
	ex.Release()
	walExec(t, writer, "INSERT INTO rows VALUES (4)")
	if n := walCount(t, writer); n != 4 {
		t.Fatalf("After Release the writer read %d rows, want 4", n)
	}
}
