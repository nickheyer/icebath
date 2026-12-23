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

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ownerLogEvery throttles in-process lock-holder warnings per database file so concurrent waiters log once per window.
const ownerLogEvery = 30 * time.Second

// heldHereText is returned when a write times out behind another write in the same process.
const heldHereText = "The session database is busy because another write in this icebath process has owned the lock for more than %s. The database " +
	"is intact, so try again in a moment."

// ladder returns the internal store write-path and writer-fallback functions to skip when identifying caller callsites.
var ladder = sync.OnceValue(func() map[string]bool {
	pkg := reflect.TypeFor[store]().PkgPath()
	return map[string]bool{pkg + ".(*store).write": true, pkg + ".(*store).writeWithin": true, pkg + ".(*store).once": true,
		pkg + ".(*store).read": true}
})

// site records caller program counters for a write request, resolving symbols only when logged without storing SQL or values.
type site struct {
	callers [8]uintptr
	depth   int
	// callback is the transaction callback PC, or 0 if unset.
	callback uintptr
}

// writeSite captures the caller callsite and callback once before a write's first attempt.
func writeSite(fn any) site {
	var at site
	// Skip runtime.Callers and writeSite frames.
	at.depth = runtime.Callers(2, at.callers[:])
	if value := reflect.ValueOf(fn); value.Kind() == reflect.Func && !value.IsNil() {
		at.callback = value.Pointer()
	}
	return at
}

// String formats the external caller and non-closure callback function names, or "?" if unavailable.
func (at site) String() string {
	caller := ""
	frames := runtime.CallersFrames(at.callers[:at.depth])
	for {
		frame, more := frames.Next()
		if frame.Function != "" && !ladder()[frame.Function] {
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

// unpackaged strips the package path prefix, returning e.g. sessions.(*store).Create.
func unpackaged(function string) string {
	return function[strings.LastIndex(function, "/")+1:]
}

// owner records the callsite and acquisition timestamp for an in-process write lock holder.
type owner struct {
	at    site
	since time.Time
}

// holding tracks the active write lock holder per database path.
var holding sync.Map

// occupying tracks the active writer-connection holder per store writer pool before and during write lock acquisition.
var occupying sync.Map

// occupy marks site as holding the writer connection of db and returns a release function.
func occupy(db *sql.DB, at site) (release func()) {
	held := &owner{at: at, since: time.Now()}
	occupying.Store(db, held)
	return func() { occupying.CompareAndDelete(db, held) }
}

// occupantOf returns the current writer-connection holder for db, if any.
func occupantOf(db *sql.DB) (*owner, bool) {
	value, ok := occupying.Load(db)
	if !ok {
		return nil, false
	}
	return value.(*owner), true
}

// ownerLog tracks the last lock-holder warning timestamp per database path. The map is made by the first warning.
var ownerLog struct {
	sync.Mutex
	at map[string]time.Time
}

// hold marks site as owning the write lock on path and returns a release function.
func hold(path string, at site) (release func()) {
	held := &owner{at: at, since: time.Now()}
	holding.Store(path, held)
	return func() { holding.CompareAndDelete(path, held) }
}

// ownerOf returns the current write lock holder for path, if any.
func ownerOf(path string) (*owner, bool) {
	value, ok := holding.Load(path)
	if !ok {
		return nil, false
	}
	return value.(*owner), true
}

// ownerDue reports whether a lock-holder warning is due for path and records now.
func ownerDue(path string, now time.Time) bool {
	ownerLog.Lock()
	defer ownerLog.Unlock()
	if last, ok := ownerLog.at[path]; ok && now.Sub(last) < ownerLogEvery {
		return false
	}
	if ownerLog.at == nil {
		ownerLog.at = map[string]time.Time{}
	}
	ownerLog.at[path] = now
	return true
}

// contended returns ErrContention (ReasonBusy) when a write lock times out, logging either the in-process holder or external lock holders.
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

// heldInProcess returns ErrContention (ReasonBusy) for in-process contention and logs holder details at most once per ownerLogEvery.
func heldInProcess(path string, at site, held *owner, patience time.Duration, err error) error {
	now := time.Now()
	if ownerDue(path, now) {
		log.Warn().Str("path", path).Str("waiter", at.String()).Str("holder", held.at.String()).Dur("held", now.Sub(held.since)).
			Dur("patience", patience).Msg("Session database write timed out waiting for another write in this process. Caller " +
			"will retry or defer (logged every " + strs.Span(ownerLogEvery) + ")")
	}
	return fault.Contention(fmt.Sprintf(heldHereText, strs.Span(patience)), err)
}
