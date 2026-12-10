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

// walLocking returns the guard locking mechanism for the current OS ("ofd", "flock", "handle", or "").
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

// walRecordLocks reports whether SQLite uses POSIX record locks that a stray close would drop.
func walRecordLocks() bool { return walLocking() != "handle" && !sqlite.OFDLockingEnabled() }

// walShared is SQLite's shared-lock byte range (0x40000002, length 510).
var walShared = guardSpan{start: 0x40000002, length: 510}

// walDeadMan is SQLite's SHM dead-man byte (offset 128).
var walDeadMan = guardSpan{start: 128, length: 1}

// walGuarded returns the expected guarded files and byte spans for path on the current OS.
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

// walConnect opens a single SQLite connection to path with query.
func walConnect(t *testing.T, path, query string) (*sql.Conn, func()) {
	t.Helper()
	addr, err := URI(path, query)
	if err != nil {
		t.Fatalf("URI(%s) failed: %v", path, err)
	}
	conn, release, err := open(context.Background(), addr)
	if err != nil {
		t.Fatalf("open(%s) failed: %v", path, err)
	}
	return conn, release
}

// walDatabase creates a WAL-mode database at path with one row in table rows and returns the open connection.
func walDatabase(t *testing.T, path string) (*sql.Conn, func()) {
	t.Helper()
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	var mode string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		release()
		t.Fatalf("PRAGMA journal_mode=WAL on %s = %q (err=%v)", path, mode, err)
	}
	walExec(t, conn, "CREATE TABLE rows (n INTEGER)")
	walExec(t, conn, "INSERT INTO rows VALUES (1)")
	return conn, release
}

// walExec executes a SQL statement on conn.
func walExec(t *testing.T, conn *sql.Conn, statement string) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), statement); err != nil {
		t.Fatalf("exec %q failed: %v", statement, err)
	}
}

// walCount returns the number of rows in table rows.
func walCount(t *testing.T, conn *sql.Conn) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM rows").Scan(&n); err != nil {
		t.Fatalf("row count failed: %v", err)
	}
	return n
}

// walExists reports whether path exists.
func walExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// walIdentity returns the guardFile identity for path or fails the test.
func walIdentity(t *testing.T, path string) guardFile {
	t.Helper()
	file, ok := guardStat(path)
	if !ok {
		t.Fatalf("guardStat(%s) failed", path)
	}
	return file
}

// walFree reports whether an exclusive lock can be acquired on path's shared range.
func walFree(t *testing.T, path string) bool {
	t.Helper()
	free, err := guardFree(path, walShared)
	if err != nil {
		t.Fatalf("guardFree(%s) failed: %v", path, err)
	}
	return free
}

// walStray opens and immediately closes each path to simulate an external open/close that drops POSIX record locks.
func walStray(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("open(%s) failed: %v", path, err)
		}
		f.Close()
	}
}

// walHandles returns the guard reference count for file and whether it is tracked.
func walHandles(file guardFile) (int, bool) {
	guarding.Lock()
	defer guarding.Unlock()
	n, counted := guarding.handles[file]
	return n, counted
}

// walHeld returns a snapshot copy of g's held map.
func walHeld(g *Guard) map[guardFile]guardSpan {
	guarding.Lock()
	defer guarding.Unlock()
	return maps.Clone(g.held)
}

// walGuardable probes whether guard locking is active on this system, verifying no-op behavior when unsupported.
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
		t.Fatalf("Hold on unsupported system = (held=%v, err=%v); expected (false, nil)", g.Held(), err)
	}
	if _, ok := OwnDescriptors(); ok && walLocking() == "" {
		t.Fatal("OwnDescriptors returned true on unsupported system")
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
		t.Fatalf("without guard, stray close left free=%v; expected %v", free, walRecordLocks())
	}
	want := walGuarded(t, path)
	g, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	if !g.Held() {
		t.Fatal("Hold left guard empty on WAL database")
	}
	if held := walHeld(g); !maps.Equal(held, want) {
		t.Fatalf("Hold guarded %v; expected %v", held, want)
	}
	walStray(t, path, path+"-shm")
	sibling, closeSibling := walConnect(t, path, "_pragma=busy_timeout(0)")
	if n := walCount(t, sibling); n != 1 {
		t.Fatalf("sibling row count = %d; expected 1", n)
	}
	closeSibling()
	if walFree(t, path) {
		t.Fatal("guarded database became free after stray close")
	}
	if now, ok := guardStat(path + "-wal"); !ok || now != wal {
		t.Fatalf("WAL changed under guard: present=%v, same=%v", ok, now == wal)
	}
	if now, ok := guardStat(path + "-shm"); !ok || now != shm {
		t.Fatalf("SHM changed under guard: present=%v, same=%v", ok, now == shm)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, conn); n != 2 {
		t.Fatalf("guarded connection row count = %d; expected 2", n)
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
		t.Fatalf("first Hold failed: %v", err)
	}
	t.Cleanup(func() { first.Release() })
	if held := walHeld(first); !maps.Equal(held, want) {
		t.Fatalf("first Hold guarded %v; expected %v", held, want)
	}
	second, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("second Hold failed: %v", err)
	}
	t.Cleanup(func() { second.Release() })
	if first, err = Hold(path, first); err != nil {
		t.Fatalf("repeated Hold on first guard failed: %v", err)
	}
	for file := range want {
		if n, _ := walHandles(file); n != 2 {
			t.Fatalf("handle count = %d; expected 2", n)
		}
	}
	if err := first.Release(); err != nil {
		t.Fatalf("first Release failed: %v", err)
	}
	for file := range want {
		if n, _ := walHandles(file); n != 1 {
			t.Fatalf("handle count after first Release = %d; expected 1", n)
		}
	}
	walStray(t, path, path+"-shm")
	if walFree(t, path) {
		t.Fatal("database was free while second guard remained active")
	}
	release()
	if logged, mapped := walExists(path+"-wal"), walExists(path+"-shm"); !logged || !mapped {
		t.Fatalf("closing connection while guarded left WAL=%v, SHM=%v; expected both true", logged, mapped)
	}
	if err := second.Release(); err != nil {
		t.Fatalf("final Release failed: %v", err)
	}
	for file := range want {
		if n, counted := walHandles(file); counted {
			t.Fatalf("handle count %d remained after final Release", n)
		}
	}
	reopened, closeReopened := walConnect(t, path, "_pragma=busy_timeout(0)")
	if n := walCount(t, reopened); n != 1 {
		t.Fatalf("reopened row count = %d; expected 1", n)
	}
	closeReopened()
	if walExists(path+"-wal") || walExists(path+"-shm") {
		t.Fatal("closing connection after final Release left WAL or SHM files behind")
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
			t.Fatalf("failed to write %s: %v", path, err)
		}
	}
	firstFile, secondFile := walIdentity(t, first), walIdentity(t, second)
	opened, err := os.Open(first)
	if err != nil {
		t.Fatalf("failed to open %s: %v", first, err)
	}
	fd := int(opened.Fd())
	listing := []Descriptor{{FD: fd, Dev: firstFile.dev, Ino: firstFile.ino}}
	if got := guardMatching(listing, firstFile); !slices.Equal(got, []int{fd}) {
		t.Fatalf("guardMatching = %v; expected [%d]", got, fd)
	}
	opened.Close()
	reused, err := os.Open(second)
	if err != nil {
		t.Fatalf("failed to open %s: %v", second, err)
	}
	defer reused.Close()
	// Stale listing recorded when fd referred to firstFile before fd was reused for secondFile.
	stale := []Descriptor{{FD: int(reused.Fd()), Dev: firstFile.dev, Ino: firstFile.ino}}
	if guardStill(int(reused.Fd()), firstFile) {
		t.Fatal("guardStill matched reused descriptor against old file")
	}
	if got := guardMatching(stale, firstFile); len(got) != 0 {
		t.Fatalf("guardMatching returned reused descriptor %v for old file", got)
	}
	if got := guardMatching(stale, secondFile); len(got) != 0 {
		t.Fatalf("guardMatching returned %v for second file from stale first-file entry", got)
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
		t.Fatalf("Hold locked unrelated file: free=%v, err=%v", free, err)
	}
	if err := g.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if !guardStill(int(reused.Fd()), secondFile) {
		t.Fatal("Release altered descriptor on second file")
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
		t.Fatal("guarded writer became free after stray close")
	}
	if err := g.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if walFree(t, path) {
		t.Fatal("writer lost its lock between Release and close")
	}
	release()
	if walExists(path+"-wal") || walExists(path+"-shm") {
		t.Fatal("close after Release left WAL or SHM files behind")
	}
	reopened, closeReopened := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeReopened)
	walExec(t, reopened, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, reopened); n != 2 {
		t.Fatalf("reopened writer row count = %d; expected 2", n)
	}
	again, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold on reopened writer failed: %v", err)
	}
	t.Cleanup(func() { again.Release() })
	if !again.Held() {
		t.Fatal("Hold left guard empty for reopened writer")
	}
	if held, want := walHeld(again), walGuarded(t, path); !maps.Equal(held, want) {
		t.Fatalf("Hold guarded %v for reopened writer; expected %v", held, want)
	}
	walStray(t, path, path+"-shm")
	if walFree(t, path) {
		t.Fatal("reopened writer became free after stray close")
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
		t.Fatalf("journal_mode = %q (err=%v); expected delete", mode, err)
	}
	if !walGuardable(t, path) {
		return
	}
	g, err := Hold(path, nil)
	if err != nil {
		t.Fatalf("Hold on rollback-journal database failed: %v", err)
	}
	t.Cleanup(func() { g.Release() })
	if g.Held() {
		t.Fatal("Hold locked rollback-journal database")
	}
	if n, counted := walHandles(walIdentity(t, path)); counted {
		t.Fatalf("rollback-journal database had %d guard handles", n)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if n := walCount(t, conn); n != 2 {
		t.Fatalf("row count after Hold = %d; expected 2", n)
	}
}

func TestOwnDescriptorsListsOpenFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listed")
	if err := os.WriteFile(path, []byte("listed"), 0o600); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("failed to open %s: %v", path, err)
	}
	own, ok := OwnDescriptors()
	if listing := walLocking() == "ofd" || walLocking() == "flock"; ok != listing {
		f.Close()
		t.Fatalf("OwnDescriptors ok = %v; expected %v", ok, listing)
	}
	if !ok {
		f.Close()
		return
	}
	file := walIdentity(t, path)
	want := Descriptor{FD: int(f.Fd()), Dev: file.dev, Ino: file.ino}
	if !slices.Contains(own, want) {
		f.Close()
		t.Fatalf("OwnDescriptors omitted open descriptor %+v", want)
	}
	f.Close()
	own, _ = OwnDescriptors()
	if i := slices.IndexFunc(own, func(d Descriptor) bool { return d.on(file) }); i >= 0 {
		t.Fatalf("OwnDescriptors listed closed descriptor %+v", own[i])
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
		t.Fatalf("Exclusive on unlocked database failed: %v", err)
	}
	t.Cleanup(ex.Release)
	if n := walCount(t, ex.Conn()); n != 1 {
		t.Fatalf("exclusive connection row count = %d; expected 1", n)
	}
	walExec(t, ex.Conn(), "CREATE TABLE filler (x BLOB)")
	walExec(t, ex.Conn(), "INSERT INTO filler VALUES (zeroblob(65536))")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if err := ex.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint failed: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if after.Size() <= before.Size()+65536 {
		t.Fatalf("Checkpoint did not flush pages to main file: size grew from %d to %d", before.Size(), after.Size())
	}
	snapshot := filepath.Join(dir, "snapshot.db")
	if err := ex.Snapshot(ctx, snapshot, time.Second); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	copied, closeCopied := walConnect(t, snapshot, "_pragma=busy_timeout(0)")
	var blobs int
	if err := copied.QueryRowContext(ctx, "SELECT COUNT(*) FROM filler").Scan(&blobs); err != nil || blobs != 1 {
		closeCopied()
		t.Fatalf("snapshot filler count = %d (err=%v); expected 1", blobs, err)
	}
	if n := walCount(t, copied); n != 1 {
		closeCopied()
		t.Fatalf("snapshot row count = %d; expected 1", n)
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
		t.Fatalf("after Promote: count=%d, sum=%d (err=%v); expected count=3, sum=60", count, sum, err)
	}
	var tables int
	err = ex.Conn().QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'filler'").Scan(&tables)
	if err != nil || tables != 0 {
		t.Fatalf("after Promote: filler table present=%v (err=%v); expected absent", tables != 0, err)
	}
	ex.Release()
	writer, closeWriter := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeWriter)
	walExec(t, writer, "INSERT INTO rows VALUES (40)")
	if n := walCount(t, writer); n != 4 {
		t.Fatalf("row count after Release = %d; expected 4", n)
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
		t.Fatalf("Exclusive during write transaction = %v; expected *Contended", err)
	}
	var problem *sqlite.Error
	if !errors.As(err, &problem) || !busy(problem) {
		t.Fatalf("*Contended wraps %v; expected SQLite busy error", contended.Err)
	}
	if contended.Path != path {
		t.Fatalf("Contended.Path = %s; expected %s", contended.Path, path)
	}
	walExec(t, conn, "COMMIT")
	other, closeOther := walConnect(t, path, "_pragma=busy_timeout(0)")
	walExec(t, other, "INSERT INTO rows VALUES (3)")
	closeOther()
	release()
	ex, err = Exclusive(ctx, path)
	if err != nil {
		t.Fatalf("Exclusive after lock release failed: %v", err)
	}
	t.Cleanup(ex.Release)
	writer, closeWriter := walConnect(t, path, "_pragma=busy_timeout(0)")
	t.Cleanup(closeWriter)
	if _, err := writer.ExecContext(ctx, "INSERT INTO rows VALUES (4)"); !busy(err) {
		t.Fatalf("write under Exclusive returned %v; expected busy error", err)
	}
	ex.Release()
	walExec(t, writer, "INSERT INTO rows VALUES (4)")
	if n := walCount(t, writer); n != 4 {
		t.Fatalf("row count after Release = %d; expected 4", n)
	}
}
