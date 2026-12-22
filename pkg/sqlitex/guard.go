package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
)

// exclusionStep is the page count per step during an Exclusion backup or restore.
const exclusionStep = 256

// guardFile identifies a guarded file by device and inode (or volume serial and file index on Windows).
type guardFile struct{ dev, ino uint64 }

// guardSpan specifies the byte range locked by a guard in a file.
type guardSpan struct{ start, length int64 }

// guarding tracks per-file reference counts across active Guard handles and serializes lock/unlock calls. The map is made when Hold first
// runs.
var guarding struct {
	sync.Mutex
	handles map[guardFile]int
}

// Descriptor represents an open file descriptor in this process along with its device and inode numbers.
type Descriptor struct {
	FD       int
	Dev, Ino uint64
}

// Guard tracks the files and byte ranges locked by Hold for a database handle so Release can unlock them.
type Guard struct {
	held map[guardFile]guardSpan
}

// Hold protects the WAL for path against stray descriptor closes in this process that would drop POSIX record locks.
// It acquires process-safe shared locks (OFD locks on Linux, flock on macOS/BSD, separate handles on Windows) on the guarded files,
// records newly locked files in g (allocating a Guard if g is nil), and skips rollback-journal databases or unsupported platforms.
func Hold(path string, g *Guard) (*Guard, error) {
	if g == nil {
		g = &Guard{}
	}
	if !Guarded() {
		return g, nil
	}
	guarding.Lock()
	defer guarding.Unlock()
	if g.held == nil {
		g.held = map[guardFile]guardSpan{}
	}
	locked, err := guardLock(path)
	if guarding.handles == nil {
		guarding.handles = map[guardFile]int{}
	}
	for file, span := range locked {
		if _, counted := g.held[file]; counted {
			continue
		}
		g.held[file] = span
		guarding.handles[file]++
	}
	return g, err
}

// Held reports whether g currently has any active file locks. Tests of the stores that own a guard read it to check that the store
// keeps its write-ahead log guarded.
func (g *Guard) Held() bool {
	if g == nil {
		return false
	}
	guarding.Lock()
	defer guarding.Unlock()
	return len(g.held) > 0
}

// Release decrements guard reference counts and unlocks files when the last handle releases them, restoring SQLite POSIX locks on Unix first.
func (g *Guard) Release() error {
	if g == nil {
		return nil
	}
	guarding.Lock()
	defer guarding.Unlock()
	last := map[guardFile]guardSpan{}
	for file, span := range g.held {
		guarding.handles[file]--
		if guarding.handles[file] > 0 {
			continue
		}
		delete(guarding.handles, file)
		last[file] = span
	}
	clear(g.held)
	if len(last) == 0 {
		return nil
	}
	return guardUnlock(last)
}

// Exclusion maintains an exclusive connection to a database so repairs, snapshots, and promotions run without concurrent writers.
type Exclusion struct {
	conn    *sql.Conn
	release func()
	once    sync.Once
}

// Contended is returned by Exclusive when another connection already has the database open.
type Contended struct {
	Path string
	// Err is the underlying SQLite error.
	Err error
}

func (e *Contended) Error() string {
	return fmt.Sprintf("Another connection has %s open, so icebath could not acquire exclusive access for repair. Quit other "+
		"icebath processes, then try again.", e.Path)
}

// Unwrap returns the underlying SQLite error.
func (e *Contended) Unwrap() error { return e.Err }

// Exclusive opens path with PRAGMA locking_mode=EXCLUSIVE and acquires the exclusive lock without waiting.
// On macOS it also enables full fsync pragmas when possible.
func Exclusive(ctx context.Context, path string) (*Exclusion, error) {
	addr, err := URI(path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return nil, err
	}
	conn, release, err := open(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("SQLite could not open %s for repair: %w.", path, err)
	}
	if runtime.GOOS == "darwin" {
		// Damaged schemas may reject these pragmas, and repair proceeds regardless.
		conn.ExecContext(ctx, "PRAGMA checkpoint_fullfsync=1")
		conn.ExecContext(ctx, "PRAGMA synchronous=FULL")
	}
	for _, statement := range []string{"PRAGMA locking_mode=EXCLUSIVE", "BEGIN EXCLUSIVE", "ROLLBACK"} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA locking_mode=NORMAL")
			release()
			if busy(err) {
				return nil, &Contended{Path: path, Err: err}
			}
			return nil, fmt.Errorf("SQLite could not acquire exclusive lock on %s for repair: %w.", path, err)
		}
	}
	return &Exclusion{conn: conn, release: release}, nil
}

// Conn returns the exclusive database connection. Any transaction started on it must finish before calling Snapshot or Promote.
func (e *Exclusion) Conn() *sql.Conn { return e.conn }

// Checkpoint runs a passive WAL checkpoint on the exclusive connection.
func (e *Exclusion) Checkpoint(ctx context.Context) error {
	_, err := e.conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)")
	return err
}

// Snapshot backs up the exclusively locked database to a new 0600 file at dst, removing dst on failure.
func (e *Exclusion) Snapshot(ctx context.Context, dst string, wait time.Duration) error {
	if err := create(dst); err != nil {
		return err
	}
	to, err := URI(dst, "_pragma=busy_timeout(5000)")
	if err == nil {
		err = e.conn.Raw(func(driverConn any) error {
			raw, ok := driverConn.(backups)
			if !ok {
				return errors.New("SQLite driver does not support online backups.")
			}
			b, err := raw.NewBackup(to)
			if err != nil {
				return err
			}
			return steps(ctx, b, exclusionStep, wait)
		})
	}
	if err != nil {
		Remove(dst)
	}
	return err
}

// Promote restores src over the exclusively locked database in place, preserving file identity for existing readers.
func (e *Exclusion) Promote(ctx context.Context, src string, wait time.Duration) error {
	from, err := URI(src, "mode=ro")
	if err != nil {
		return err
	}
	return e.conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("SQLite driver does not support online restores.")
		}
		b, err := raw.NewRestore(from)
		if err != nil {
			return err
		}
		return steps(ctx, b, exclusionStep, wait)
	})
}

// Release restores normal locking mode and closes the exclusive connection. Subsequent calls are no-ops.
func (e *Exclusion) Release() {
	e.once.Do(func() {
		e.conn.ExecContext(context.Background(), "PRAGMA locking_mode=NORMAL")
		e.release()
	})
}
