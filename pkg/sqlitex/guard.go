package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
)

// exclusionStep is how many pages a copy through an Exclusion moves in one step before it checks its context again
const exclusionStep = 256

// guardFile identifies a file the guard locks: its device and inode on unix, its volume serial number and file index on Windows
type guardFile struct{ dev, ino uint64 }

// guardSpan is the byte range the guard locks in one file
type guardSpan struct{ start, length int64 }

// guarding counts, by file, the handles in this process that keep a guard on it. A descriptor has one lock however many handles took it,
// so only the last handle to release a file unlocks it. The mutex also serializes the locking itself
var guarding = struct {
	sync.Mutex
	handles map[guardFile]int
}{handles: map[guardFile]int{}}

// Descriptor is one file descriptor this process has open, with the device number and inode number for its file
type Descriptor struct {
	FD       int
	Dev, Ino uint64
}

// Guard records the files Hold locked for one handle on a database, with the byte range in each, so that Release can unlock them. A
// nil Guard and the zero Guard have no locks
type Guard struct {
	held map[guardFile]guardSpan
}

// Hold protects the write-ahead log for the database at path from a close elsewhere in this process. SQLite keeps a live log safe with
// two POSIX record locks: a shared lock on the shared range in the database file and a shared lock on the dead-man byte in its shared
// memory. A POSIX lock belongs to the process, so any open and close of either file anywhere in this process, by a probe, a plugin or
// a tool, drops both locks. The next process to close the database then takes the file alone, checkpoints, and removes the log and the
// shared memory this process still uses.
//
// Hold locks the same ranges again with a lock that such a close leaves in place. Linux takes an open file description lock on both
// ranges, through every descriptor this process has open on the two files. macOS and the BSDs take a shared flock on the database file
// through every descriptor open on it, and they check that flock against the record locks SQLite takes. A flock on the shared memory
// would refuse the log locks SQLite takes there for this process, so macOS and the BSDs guard the database file only. Windows locks
// both ranges through separate handles that the guard opens. A closing process then fails to lock the database exclusively and
// leaves the log where it is.
//
// Hold adds the files it locked to g and returns g, or a new Guard when g is nil. Calling Hold again with the same Guard locks
// descriptors opened since, such as a new connection in the pool or shared memory made by the first write, and never counts a file
// twice. Hold locks nothing while the database keeps a rollback journal, because there the range would block commits from this process.
// On a system without a suitable lock Hold leaves g unchanged. The error explains the locks Hold could not take and is meant for the
// log. The guard keeps every lock Hold took in either case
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
	for file, span := range locked {
		if _, counted := g.held[file]; counted {
			continue
		}
		g.held[file] = span
		guarding.handles[file]++
	}
	return g, err
}

// Held reports whether the guard has a lock on any file
func (g *Guard) Held() bool {
	if g == nil {
		return false
	}
	guarding.Lock()
	defer guarding.Unlock()
	return len(g.held) > 0
}

// Release gives up the claim this handle has on the files it guards. The last handle in the process to release a file unlocks it on
// every descriptor still open on it. On unix the record lock SQLite expects to have on each range is taken again first, so an open
// connection is never left without a lock. The handle calls Release before it closes its database, so that a last close in this
// process still ends the log the way SQLite intends. The handle also calls Release before it switches the database to a rollback
// journal, because SQLite needs the file alone for that switch and the guard refuses it. The error explains the locks Release could not
// give up and is meant for the log. A nil Guard has nothing to release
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

// Exclusion is one connection to a database that keeps every other connection out of the file, in this process and in others, until
// Release. A repair runs its statements, its snapshot and its promotion on this connection, so no writer commits a change between them
type Exclusion struct {
	conn    *sql.Conn
	release func()
	once    sync.Once
}

// Contended is the error Exclusive returns when another connection has the database open, in this process or in another
type Contended struct {
	Path string
	// Err is the error SQLite gave
	Err error
}

func (e *Contended) Error() string {
	return fmt.Sprintf("Another connection has the database %s open, so icebath could not take it alone for a repair. Quit the other "+
		"icebath terminals and servers, then try again.", e.Path)
}

// Unwrap returns the error SQLite gave
func (e *Contended) Unwrap() error { return e.Err }

// Exclusive opens one connection to the existing database at path and takes the file alone. The connection sets the exclusive locking
// mode, then begins an exclusive transaction and rolls it back. That leaves the connection with the file lock and no open transaction,
// which an online backup needs at each end. Exclusive waits for nobody: when another connection has the database open, readers
// included, it returns a *Contended at once. On macOS the connection also syncs in full, because fsync there does not order writes and
// a repair rewrites pages in place
func Exclusive(ctx context.Context, path string) (*Exclusion, error) {
	addr, err := URI(path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return nil, err
	}
	conn, release, err := open(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("SQLite could not open the database %s for a repair: %w.", path, err)
	}
	if runtime.GOOS == "darwin" {
		// A file with a damaged schema refuses these, and the repair goes ahead without them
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
			return nil, fmt.Errorf("SQLite could not take the database %s alone for a repair: %w.", path, err)
		}
	}
	return &Exclusion{conn: conn, release: release}, nil
}

// Conn returns the connection that has the database alone, for the statements a repair runs on it. A transaction begun on it must end
// before Snapshot or Promote runs
func (e *Exclusion) Conn() *sql.Conn { return e.conn }

// Checkpoint copies the committed pages from the write-ahead log into the database file, waiting for nobody
func (e *Exclusion) Checkpoint(ctx context.Context) error {
	_, err := e.conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)")
	return err
}

// Snapshot copies the database into a new file at dst through the connection that has it alone, so the copy is the file exactly at that
// moment. The copy checks ctx between steps of exclusionStep pages and waits up to wait for a step that finds dst busy. Snapshot makes
// dst readable and writable by its owner only, and removes it again when the copy fails
func (e *Exclusion) Snapshot(ctx context.Context, dst string, wait time.Duration) error {
	made, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	made.Close()
	to, err := URI(dst, "_pragma=busy_timeout(5000)")
	if err == nil {
		err = e.conn.Raw(func(driverConn any) error {
			raw, ok := driverConn.(backups)
			if !ok {
				return errors.New("icebath's SQLite driver does not support online backups.")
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

// Promote writes the database at src, page by page, over the guarded database through the connection that has it alone. The file keeps
// its identity, so the handles other processes keep on it read the new pages, and no writer can commit between the snapshot and the
// promotion. The copy checks ctx between steps of exclusionStep pages and waits up to wait for a step that finds src busy
func (e *Exclusion) Promote(ctx context.Context, src string, wait time.Duration) error {
	from, err := URI(src, "mode=ro")
	if err != nil {
		return err
	}
	return e.conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backups)
		if !ok {
			return errors.New("icebath's SQLite driver does not support restores.")
		}
		b, err := raw.NewRestore(from)
		if err != nil {
			return err
		}
		return steps(ctx, b, exclusionStep, wait)
	})
}

// Release leaves the exclusive locking mode, so the file is never left pinned, and closes the connection. Calling it again does nothing
func (e *Exclusion) Release() {
	e.once.Do(func() {
		e.conn.ExecContext(context.Background(), "PRAGMA locking_mode=NORMAL")
		e.release()
	})
}
