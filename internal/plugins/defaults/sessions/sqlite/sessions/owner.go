package sessions

import (
	"cmp"
	"database/sql"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ownerLogEvery is how often the log names the write of this process that holds the write lock of one database file. In a real stall every
// waiting write gives up at about the same time, and one line that names the holder says more than a line for each waiter
const ownerLogEvery = 30 * time.Second

// heldHereText is the sentence for a write that waited its whole patience while another write of this same process held the write lock.
// It is told apart from a write that another process held up
const heldHereText = "The session database is busy, because another write of this icebath has held it for more than %s. The database " +
	"itself is fine, so try again in a moment."

// ladder has the functions of the store's own write path, and its read entry for a read served on the writer connection, which a site
// passes over to name the function that asked for the write or the read
var ladder = func() map[string]bool {
	pkg := reflect.TypeFor[store]().PkgPath()
	return map[string]bool{pkg + ".(*store).write": true, pkg + ".(*store).writeWithin": true, pkg + ".(*store).once": true,
		pkg + ".(*store).read": true}
}()

// site is where a write was asked for, kept as program counters and turned into function names only when a log line needs them. No
// statement, argument or value of the write is kept
type site struct {
	callers [8]uintptr
	depth   int
	// callback is the function that runs inside the write transaction, zero when the write named none
	callback uintptr
}

// writeSite records where the write that runs fn was asked for. The write path calls it once for each write, before the first attempt
func writeSite(fn any) site {
	var at site
	// The first two frames are runtime.Callers and writeSite
	at.depth = runtime.Callers(2, at.callers[:])
	if value := reflect.ValueOf(fn); value.Kind() == reflect.Func && !value.IsNil() {
		at.callback = value.Pointer()
	}
	return at
}

// String names the function that asked for the write, past the store's own write path, and after an arrow the function that ran inside
// the transaction when it is not a closure of the first. A site that names neither is a question mark
func (at site) String() string {
	caller := ""
	frames := runtime.CallersFrames(at.callers[:at.depth])
	for {
		frame, more := frames.Next()
		if frame.Function != "" && !ladder[frame.Function] {
			caller = unpackaged(frame.Function)
			break
		}
		if !more {
			break
		}
	}
	callback := ""
	if at.callback != 0 {
		if fn := runtime.FuncForPC(at.callback); fn != nil {
			callback = unpackaged(fn.Name())
		}
	}
	switch {
	case caller == "":
		caller = callback
	case callback != "" && !strings.HasPrefix(callback, caller+"."):
		caller += " -> " + callback
	}
	return cmp.Or(caller, "?")
}

// unpackaged returns a function name without the path of its package, such as sessions.(*store).Create
func unpackaged(function string) string {
	return function[strings.LastIndex(function, "/")+1:]
}

// owner is the write of this process that holds the write lock of a database file: where it was asked for, and since when it holds the
// lock
type owner struct {
	at    site
	since time.Time
}

// holding has the owner of the write lock of each database file this process writes, by path. SQLite lets one connection at a time hold
// the write lock of a file, so a path has one owner at most, whichever store of the process opened the connection
var holding sync.Map

// occupying has the write of this process that holds the writer connection of each store, by the store's writer pool. The one writer
// connection is the store's writer mutex: a write takes it before it waits for another process's lock, keeps it while its transaction
// runs and commits, and gives it back after. A write that waits its whole patience for the connection names this record, also while
// the write that holds the connection still waits for another process's lock and holds no lock of its own yet
var occupying sync.Map

// occupy records that the write asked for at the site holds the writer connection of db from now on. The write path calls it as soon as
// it took the connection, and calls the release before it gives the connection back. A release removes only its own record
func occupy(db *sql.DB, at site) (release func()) {
	held := &owner{at: at, since: time.Now()}
	occupying.Store(db, held)
	return func() { occupying.CompareAndDelete(db, held) }
}

// occupantOf returns the write of this process that holds the writer connection of db, and false when none does
func occupantOf(db *sql.DB) (*owner, bool) {
	value, ok := occupying.Load(db)
	if !ok {
		return nil, false
	}
	return value.(*owner), true
}

// ownerLog has when the log last named the holder of the write lock of each database file, by path
var ownerLog = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

// hold records that the write asked for at the site holds the write lock of the database at path from now on. The write path calls it as
// soon as its transaction began, and calls the release as soon as the transaction committed or rolled back. A release removes only its
// own record
func hold(path string, at site) (release func()) {
	held := &owner{at: at, since: time.Now()}
	holding.Store(path, held)
	return func() { holding.CompareAndDelete(path, held) }
}

// ownerOf returns the write of this process that holds the write lock of the database at path, and false when none does
func ownerOf(path string) (*owner, bool) {
	value, ok := holding.Load(path)
	if !ok {
		return nil, false
	}
	return value.(*owner), true
}

// ownerDue reports whether the log may name the holder of the write lock of the database at path at now, and marks the line logged when
// it may: once in each ownerLogEvery for the file
func ownerDue(path string, now time.Time) bool {
	ownerLog.Lock()
	defer ownerLog.Unlock()
	if last, ok := ownerLog.at[path]; ok && now.Sub(last) < ownerLogEvery {
		return false
	}
	ownerLog.at[path] = now
	return true
}

// contended returns the error for a write asked for at the site that waited its whole patience for the write lock of the database at
// path and gave up: ErrContention with the busy reason and err in its chain, which callers retry or defer and never take for damage. A
// write of this process that holds the lock is named in the log, at most once each ownerLogEvery for the file, and the sentence says
// the holder is in this icebath. Otherwise holders describes the processes that hold locks on the file for the log
func contended(path string, at site, patience time.Duration, holders func() string, err error) error {
	if held, ok := ownerOf(path); ok {
		return heldInProcess(path, at, held, patience, err)
	}
	described := ""
	if holders != nil {
		described = holders()
	}
	log.Warn().Str("path", path).Str("waiter", at.String()).Dur("after", patience).Str("holders", described).
		Msg("Session database write lock unavailable")
	return fault.Contention(fmt.Sprintf(lockedText, strs.Span(patience)), err)
}

// heldInProcess returns the error for a write asked for at the site that waited its whole patience behind held, a write of this process:
// ErrContention with the busy reason and err in its chain, with the sentence that says the holder is in this icebath. The log names the
// holder, where it was asked for and how long it has held on, at most once each ownerLogEvery for the database at path
func heldInProcess(path string, at site, held *owner, patience time.Duration, err error) error {
	now := time.Now()
	if ownerDue(path, now) {
		log.Warn().Str("path", path).Str("waiter", at.String()).Str("holder", held.at.String()).Dur("held", now.Sub(held.since)).
			Dur("patience", patience).Msg("A session database write waited out its patience for the write lock, which another write " +
			"of this process holds, not another process. The caller retries or defers the write. The holder of the lock of one file " +
			"is logged once every " + strs.Span(ownerLogEvery))
	}
	return fault.Contention(fmt.Sprintf(heldHereText, strs.Span(patience)), err)
}
