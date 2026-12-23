package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// behindPool opens a pool of at most size connections on path with the URI query, and closes it when the test ends.
func behindPool(t *testing.T, path, query string, size int) *sql.DB {
	t.Helper()
	uri, err := URI(path, query)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(size)
	t.Cleanup(func() { db.Close() })
	return db
}

// behindDatabase makes a database at a new path in journal mode mode with a table t, and returns a pool of one connection on it with a
// busy timeout of five seconds.
func behindDatabase(t *testing.T, mode string) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "behind.db")
	db := behindPool(t, path, "_pragma=busy_timeout(5000)", 1)
	if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x INTEGER)"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

// writeLock holds the write lock of the database at path on a connection of its own until the returned function releases it.
func writeLock(t *testing.T, path string) func() {
	t.Helper()
	holder, err := behindPool(t, path, "_pragma=busy_timeout(5000)", 1).Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Error(err)
		}
		holder.Close()
	}
}

func TestBehindReportsWhetherAWriterHoldsTheLock(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, path := behindDatabase(t, mode)
			if ok, err := Behind(ctx, db); !ok || err != nil {
				t.Fatalf("Behind = %v, %v with no writer, want true", ok, err)
			}
			release := writeLock(t, path)
			began := time.Now()
			ok, err := Behind(ctx, db)
			if ok || err != nil {
				t.Fatalf("Behind = %v, %v while another connection held the write lock, want false and no error", ok, err)
			}
			// The connection waits five seconds on a lock; Behind must not wait on it at all.
			if waited := time.Since(began); waited >= 2*time.Second {
				t.Fatalf("Behind waited %s on the write lock, want no wait", waited)
			}
			release()
			if ok, err := Behind(ctx, db); !ok || err != nil {
				t.Fatalf("Behind = %v, %v after the writer released the lock, want true", ok, err)
			}
			// The pool's one connection went back with its busy timeout and without a transaction.
			var timeout int
			if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
				t.Fatalf("busy_timeout = %d (%v) after Behind, want 5000", timeout, err)
			}
			release = writeLock(t, path)
			release()
		})
	}
}

func TestBehindRefusesAReadOnlyConnection(t *testing.T) {
	_, path := behindDatabase(t, "wal")
	ro := behindPool(t, path, "mode=ro&_pragma=busy_timeout(5000)", 1)
	// SQLite begins only a read transaction for BEGIN IMMEDIATE on a read-only connection, which would report true without the lock.
	release := writeLock(t, path)
	defer release()
	if ok, err := Behind(t.Context(), ro); ok || !errors.Is(err, errReadOnly) {
		t.Fatalf("Behind = %v, %v on a read-only connection, want false and errReadOnly", ok, err)
	}
}

func TestBehindDoesNotWaitLongForABusyPool(t *testing.T) {
	ctx := t.Context()
	db, _ := behindDatabase(t, "wal")
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	began := time.Now()
	if ok, err := Behind(ctx, db); ok || err != nil {
		t.Fatalf("Behind = %v, %v while the pool's connection was in use, want false and no error", ok, err)
	}
	if waited := time.Since(began); waited < behindWait || waited >= 2*time.Second {
		t.Fatalf("Behind waited %s for a connection, want %s", waited, behindWait)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := Behind(ended, db); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("Behind = %v, %v with an ended context, want false and its error", ok, err)
	}
}

func TestBehindChangesNoFileAndNoDataVersion(t *testing.T) {
	probe := fsx.NewWatch(t.TempDir())
	defer probe.Close()
	for trusted := time.Now().Add(10 * time.Second); !probe.Trusted(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(trusted) {
			t.Fatal("file notifications were never trusted")
		}
	}
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, path := behindDatabase(t, mode)
			reader, err := behindPool(t, path, "_pragma=busy_timeout(5000)", 1).Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			var before, after int64
			if err := reader.QueryRowContext(ctx, "PRAGMA data_version").Scan(&before); err != nil {
				t.Fatal(err)
			}
			watch := fsx.NewNameWatch(path, path+"-wal", path+"-journal")
			defer watch.Close()
			for trusted := time.Now().Add(10 * time.Second); !watch.Trusted(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(trusted) {
					t.Fatal("the name watch was never trusted")
				}
			}
			// Let the notifications of making the database pass.
			time.Sleep(200 * time.Millisecond)
			select {
			case <-watch.Changed():
			default:
			}
			for range 20 {
				if ok, err := Behind(ctx, db); !ok || err != nil {
					t.Fatalf("Behind = %v, %v, want true", ok, err)
				}
			}
			// A watcher that goes behind the writers on every notification must never notify itself.
			select {
			case <-watch.Changed():
				t.Fatal("Behind changed a database file")
			case <-time.After(500 * time.Millisecond):
			}
			if err := reader.QueryRowContext(ctx, "PRAGMA data_version").Scan(&after); err != nil || after != before {
				t.Fatalf("data_version went from %d to %d (%v) across Behind, want no change", before, after, err)
			}
		})
	}
}

func TestBehindRetryDoublesUpToTheMost(t *testing.T) {
	for _, c := range []struct{ previous, most, want time.Duration }{
		{0, 2 * time.Second, behindFirst},
		{behindFirst, 2 * time.Second, 2 * behindFirst},
		{1500 * time.Millisecond, 2 * time.Second, 2 * time.Second},
		{0, time.Millisecond, time.Millisecond},
	} {
		if got := BehindRetry(c.previous, c.most); got != c.want {
			t.Errorf("BehindRetry(%s, %s) = %s, want %s", c.previous, c.most, got, c.want)
		}
	}
}
