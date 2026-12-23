package sessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// These tests run against real SQLite files and real file notifications, so they wait in real time. Each wait for a report allows three
// times changesEvery, the poller's slowest timer, so only a poller that never reads again fails it.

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

// heard waits up to within for changes to report id, or a full refresh, and reports whether it did.
func heard(changes <-chan []string, id string, within time.Duration) bool {
	for wait := time.After(within); ; {
		select {
		case ids := <-changes:
			if ids == nil || slices.Contains(ids, id) {
				return true
			}
		case <-wait:
			return false
		}
	}
}

// subscribed creates a session in here, subscribes to here, and returns once a session there creates was reported and the notifications
// of its commit have passed.
func subscribed(t *testing.T, here, there *store) (<-chan []string, func()) {
	t.Helper()
	ctx := t.Context()
	if _, err := here.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"}); err != nil {
		t.Fatal(err)
	}
	changes, stop := here.Subscribe()
	first, err := there.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if !heard(changes, first.GetId(), 3*changesEvery) {
		stop()
		t.Fatal("the first session was never reported")
	}
	time.Sleep(500 * time.Millisecond)
	for drained := false; !drained; {
		select {
		case <-changes:
		default:
			drained = true
		}
	}
	return changes, stop
}

// created creates a session in st.
func created(t *testing.T, st *store) *sessionsv1.Session {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	return made
}

// pinReaders begins a read transaction on every reader connection of st and puts the connections back in its pool, so the reads of st
// see the database as it is now. The returned function ends those transactions.
func pinReaders(t *testing.T, st *store) func() {
	t.Helper()
	ctx := t.Context()
	st.mu.Lock()
	reader := st.reader
	st.mu.Unlock()
	size := reader.Stats().MaxOpenConnections
	var held []*sql.Conn
	for range size {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM changes").Scan(&n); err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	for _, conn := range held {
		conn.Close()
	}
	return func() {
		held = held[:0]
		for range size {
			conn, err := reader.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conn.ExecContext(ctx, "ROLLBACK")
			held = append(held, conn)
		}
		for _, conn := range held {
			conn.Close()
		}
	}
}

// writeLock holds the write lock of the database at path on a connection of its own, as a writer does from before it writes its frames
// until after it published them, and returns the function that releases it.
func writeLock(t *testing.T, path string) func() {
	t.Helper()
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := db.Conn(t.Context())
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Error(err)
		}
		holder.Close()
		db.Close()
	}
}

// TestPollerReportsACommitItsWokenReadCouldNotSee covers a commit that raises its file notification as it writes its WAL frames but
// publishes them to readers only after syncing them, while it still holds the write lock: the read the notification wakes can run in
// between and miss the commit, and no file changes after that. Here the poller's reads see the database as it was before the commit
// until the commit becomes visible, and another connection holds the write lock from before the poller can wait out the writer until
// after the commit became visible, as the committing writer does.
func TestPollerReportsACommitItsWokenReadCouldNotSee(t *testing.T) {
	dir := t.TempDir()
	here, _ := openTestStore(t, dir)
	there, _ := openTestStore(t, dir)
	trustNotifications(t)
	changes, stop := subscribed(t, here, there)
	defer stop()
	here.mu.Lock()
	writer, path := here.db, here.path
	here.mu.Unlock()
	// The writer connection of this process is busy, so the poller cannot wait out any writer until the lock below is held.
	busy, err := writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	unpin := pinReaders(t, here)
	made := created(t, there)
	release := writeLock(t, path)
	busy.Close()
	time.Sleep(500 * time.Millisecond)
	select {
	case ids := <-changes:
		if ids == nil || slices.Contains(ids, made.GetId()) {
			t.Fatalf("reported %v while the reads could not see the commit, so the test does not model the race", ids)
		}
	default:
	}
	// The commit becomes visible, and then its writer lets go of the lock.
	unpin()
	release()
	if !heard(changes, made.GetId(), 3*changesEvery) {
		t.Fatalf("session %s never reported in %s after the commit became visible: the poller reads only on a file notification",
			made.GetId(), 3*changesEvery)
	}
}

// failingConnector is a reader pool whose every connection fails to open, and closes tried at the first attempt.
type failingConnector struct {
	once  sync.Once
	tried chan struct{}
}

func (c *failingConnector) Connect(context.Context) (driver.Conn, error) {
	c.once.Do(func() { close(c.tried) })
	return nil, errors.New("disk I/O error")
}

func (c *failingConnector) Driver() driver.Driver { return nil }

// TestPollerReadsAgainAfterAFailedRead covers a read that a notification wakes and that fails: nothing changes on disk after it, so the
// poller must read again on its own.
func TestPollerReadsAgainAfterAFailedRead(t *testing.T) {
	dir := t.TempDir()
	here, _ := openTestStore(t, dir)
	there, _ := openTestStore(t, dir)
	trustNotifications(t)
	changes, stop := subscribed(t, here, there)
	defer stop()
	failing := &failingConnector{tried: make(chan struct{})}
	broken := sql.OpenDB(failing)
	defer broken.Close()
	here.mu.Lock()
	reader := here.reader
	here.reader = broken
	here.mu.Unlock()
	made := created(t, there)
	select {
	case <-failing.tried:
	case <-time.After(3 * changesEvery):
		here.mu.Lock()
		here.reader = reader
		here.mu.Unlock()
		t.Fatal("the poller never read after the commit")
	}
	here.mu.Lock()
	here.reader = reader
	here.mu.Unlock()
	if !heard(changes, made.GetId(), 3*changesEvery) {
		t.Fatalf("session %s never reported in %s after a failed read: the poller does not read again", made.GetId(), 3*changesEvery)
	}
}

// TestSubscribeReportsAChangeCommittedRightAfterItReturns covers the poller that Subscribe starts: a change committed after Subscribe
// returns must be reported even when the poller reads where the change log stands only after that commit.
func TestSubscribeReportsAChangeCommittedRightAfterItReturns(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	here, _ := openTestStore(t, dir)
	there, _ := openTestStore(t, dir)
	trustNotifications(t)
	created(t, here)
	here.mu.Lock()
	reader := here.reader
	here.mu.Unlock()
	// Every reader connection is in use, so the poller cannot read the change log until they come back.
	var held []*sql.Conn
	for range reader.Stats().MaxOpenConnections {
		conn, err := reader.Conn(ctx)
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
	type subscription struct {
		changes <-chan []string
		stop    func()
	}
	subscriptions := make(chan subscription, 1)
	go func() {
		changes, stop := here.Subscribe()
		subscriptions <- subscription{changes, stop}
	}()
	var sub subscription
	var made *sessionsv1.Session
	select {
	case sub = <-subscriptions:
		// Subscribe returned before the poller could read, and the change lands before it does.
		made = created(t, there)
		giveBack()
	case <-time.After(500 * time.Millisecond):
		giveBack()
		sub = <-subscriptions
		made = created(t, there)
	}
	defer sub.stop()
	if !heard(sub.changes, made.GetId(), 3*changesEvery) {
		t.Fatalf("session %s, created after Subscribe returned, never reported in %s", made.GetId(), 3*changesEvery)
	}
}

// TestPollerFollowsTheStoreToANewlyConfiguredDatabase covers settings that point the store to another database, which another process
// writes. The poller must watch the new database and read it as a database of its own: its change log starts over, so the poller's
// place in the old one says nothing about it.
func TestPollerFollowsTheStoreToANewlyConfiguredDatabase(t *testing.T) {
	dir := t.TempDir()
	here, _ := openTestStore(t, dir)
	there, _ := openTestStore(t, dir)
	trustNotifications(t)
	changes, stop := subscribed(t, here, there)
	defer stop()
	// Take the change log of the first database well past where the new one starts.
	var last *sessionsv1.Session
	for range 10 {
		last = created(t, there)
	}
	if !heard(changes, last.GetId(), 3*changesEvery) {
		t.Fatal("the sessions of the first database were never reported")
	}
	second := filepath.Join(t.TempDir(), "second.db")
	third, _ := openTestStore(t, t.TempDir())
	if err := third.config.Set(sqliteconfig.Path, second); err != nil {
		t.Fatal(err)
	}
	// Another operation of this process holds the database while the settings change, so the poller cannot follow the store at once.
	here.gate.RLock()
	if err := here.config.Set(sqliteconfig.Path, second); err != nil {
		here.gate.RUnlock()
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	here.gate.RUnlock()
	made := created(t, third)
	if !heard(changes, made.GetId(), 3*changesEvery) {
		t.Fatalf("session %s in the newly configured database never reported in %s", made.GetId(), 3*changesEvery)
	}
}
