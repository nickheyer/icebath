package room

import (
	"database/sql"
	"net/url"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// These tests run against a real SQLite file and real file notifications, so they wait in real time. Each wait for a wake allows three
// times feedLook, the feed's slowest timer, so only a feed that never reads again fails it.

// trustNotifications waits until this process trusts file notifications, as a running icebath does after its first seconds.
func trustNotifications(t *testing.T) {
	t.Helper()
	probe := fsx.NewWatch(t.TempDir())
	defer probe.Close()
	for trusted := time.Now().Add(10 * time.Second); !probe.Trusted(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(trusted) {
			t.Fatal("file notifications were never trusted")
		}
	}
}

// otherProcess opens the rooms database of s on a pool of its own, as another icebath process does.
func otherProcess(t *testing.T, s *Store) *sql.DB {
	t.Helper()
	uri, err := sqlitex.URI(s.path(), url.Values{"_pragma": {"busy_timeout(5000)", "synchronous(FULL)"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	return other
}

// woken reports whether changes closes within 3*feedLook.
func woken(changes <-chan struct{}) bool {
	select {
	case <-changes:
		return true
	case <-time.After(3 * feedLook):
		return false
	}
}

// TestFeedReportsACommitItsWokenReadCouldNotSee covers a commit that raises its file notification as it writes its WAL frames but
// publishes them to readers only after syncing them, while it still holds the write lock: the read the notification wakes can run in
// between and miss the commit, and no file changes after that. Here the feed's reads see the database as it was before the commit until
// the commit becomes visible, and another connection holds the write lock from before the feed can wait out the writer until after the
// commit became visible, as the committing writer does.
func TestFeedReportsACommitItsWokenReadCouldNotSee(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	trustNotifications(t)
	if s.Changes() == nil {
		t.Fatal("no change feed")
	}
	f := s.feedOf()
	for read := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.look.Lock()
		ready := f.conn != nil && f.known
		f.look.Unlock()
		if ready {
			break
		}
		if time.Now().After(read) {
			t.Fatal("the feed never read the database")
		}
	}
	other := otherProcess(t, s)
	// A first commit makes the feed read and wait again, now trusting notifications, so it keeps no timer.
	first := s.Changes()
	if _, err := other.ExecContext(ctx, "CREATE TABLE feed_first(x INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if !woken(first) {
		t.Fatal("the first commit was never reported")
	}
	time.Sleep(200 * time.Millisecond)
	db, err := s.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Every free connection of the store's pool is in use, so the feed cannot wait out any writer until the lock below is held.
	var held []*sql.Conn
	for stats := db.Stats(); len(held) < stats.MaxOpenConnections-stats.InUse; {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	if len(held) == 0 {
		t.Fatal("the store's pool has no free connection")
	}
	// The feed's reads see the database as it is now.
	f.look.Lock()
	_, err = f.conn.ExecContext(ctx, "BEGIN")
	var n int
	if err == nil {
		err = f.conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&n)
	}
	f.look.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waiter := s.Changes()
	if _, err := other.ExecContext(ctx, "CREATE TABLE feed_probe(x INTEGER)"); err != nil {
		t.Fatal(err)
	}
	lock := held[0]
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	for _, conn := range held[1:] {
		conn.Close()
	}
	time.Sleep(500 * time.Millisecond)
	select {
	case <-waiter:
		t.Fatal("woken while the reads could not see the commit, so the test does not model the race")
	default:
	}
	// The commit becomes visible, and then its writer lets go of the lock.
	f.look.Lock()
	f.conn.ExecContext(ctx, "ROLLBACK")
	f.look.Unlock()
	if _, err := lock.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if !woken(waiter) {
		t.Fatalf("never woken in %s after the commit became visible: the feed reads only on a file notification", 3*feedLook)
	}
}

// TestChangesReportsAChangeCommittedRightAfterItReturns covers the feed that Changes starts: a change committed after Changes returns
// must close the channel it returned, even when the feed first reads the database only after that commit.
func TestChangesReportsAChangeCommittedRightAfterItReturns(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	trustNotifications(t)
	db, err := s.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other := otherProcess(t, s)
	// Every connection of the store's pool is in use, so the feed cannot read the database until they come back.
	var held []*sql.Conn
	for stats := db.Stats(); len(held) < stats.MaxOpenConnections-stats.InUse; {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	giveBack := func() {
		for _, conn := range held {
			conn.Close()
		}
	}
	returned := make(chan (<-chan struct{}), 1)
	go func() { returned <- s.Changes() }()
	var changes <-chan struct{}
	select {
	case changes = <-returned:
		// Changes returned before the feed could read, and the change lands before it does.
		if _, err := other.ExecContext(ctx, "CREATE TABLE feed_late(x INTEGER)"); err != nil {
			t.Fatal(err)
		}
		giveBack()
	case <-time.After(500 * time.Millisecond):
		giveBack()
		changes = <-returned
		if _, err := other.ExecContext(ctx, "CREATE TABLE feed_late(x INTEGER)"); err != nil {
			t.Fatal(err)
		}
	}
	if changes == nil {
		t.Fatal("no change feed")
	}
	if !woken(changes) {
		t.Fatalf("a change committed after Changes returned never closed its channel in %s", 3*feedLook)
	}
}

// TestFeedTriesItsConnectionAgain covers a feed whose first connection fails to open, as one does while the process is out of file
// descriptors: the feed must try again and report what changed meanwhile, rather than stop for good.
func TestFeedTriesItsConnectionAgain(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the test makes the database unreadable with file permissions, which Windows and root ignore")
	}
	s := testStore(t)
	ctx := t.Context()
	trustNotifications(t)
	db, err := s.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The pool keeps no idle connection and the file cannot be opened, so the feed's connection fails to open.
	db.SetMaxIdleConns(0)
	if err := os.Chmod(s.path(), 0); err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			os.Chmod(s.path(), 0o600)
			db.SetMaxIdleConns(2)
		}
	}
	defer restore()
	returned := make(chan (<-chan struct{}), 1)
	go func() { returned <- s.Changes() }()
	var changes <-chan struct{}
	select {
	case changes = <-returned:
	case <-time.After(3 * feedLook):
		t.Fatal("Changes never returned while the feed could not connect")
	}
	if changes == nil {
		t.Fatal("no change feed")
	}
	time.Sleep(200 * time.Millisecond)
	restore()
	other := otherProcess(t, s)
	if _, err := other.ExecContext(ctx, "CREATE TABLE feed_after(x INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if !woken(changes) {
		t.Fatalf("the feed never reported a change in %s after its connection failed once", 3*feedLook)
	}
}
