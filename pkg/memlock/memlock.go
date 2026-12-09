// Package memlock provides locks for in-memory state. Storage I/O must never run while a goroutine holds such a lock: a goroutine that
// waits on the session database while it holds the lock stalls every goroutine that needs the lock. Each Lock and RW therefore records
// the goroutine that holds it and the code that took it. The session store calls Check at its read and write entry points, and Check
// reports storage access by a goroutine that holds a memlock.
//
// The fix for a report is to read storage first and to take the lock only for the in-memory part. A section that allowlist.txt lists
// is known debt and passes the check. The list has no entries and may only shrink, which the package tests enforce.
//
// Check runs in one of three modes, which SetMode changes. Raise returns an *UnderLock error, Warn logs one warning for each section on
// its first storage I/O, and Off skips the check. A test binary starts in Raise, so a test that does storage I/O under a memlock fails,
// and every other program starts in Warn.
package memlock

import (
	"context"
	_ "embed"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog/log"
)

// Mode selects what Check does when a goroutine does storage I/O under a memlock
type Mode int32

const (
	// Warn logs one warning for each section on its first storage I/O and lets every call run
	Warn Mode = iota
	// Raise makes Check return an *UnderLock error, so the storage call fails
	Raise
	// Off skips the check
	Off
)

// String returns the mode name: warn, raise or off
func (m Mode) String() string {
	switch m {
	case Warn:
		return "warn"
	case Raise:
		return "raise"
	case Off:
		return "off"
	}
	return "mode " + strconv.Itoa(int(m))
}

// mode is the current Mode: Raise in a test binary and Warn in every other program
var mode = begin()

// begin returns the starting mode: Raise when testing.Testing reports a test binary, otherwise Warn
func begin() *atomic.Int32 {
	start := new(atomic.Int32)
	if testing.Testing() {
		start.Store(int32(Raise))
	}
	return start
}

// SetMode sets the Check mode for every goroutine and returns the previous mode. A value other than Raise and Off works like Warn
func SetMode(m Mode) Mode {
	return Mode(mode.Swap(int32(m)))
}

// UnderLock is the error that Check returns in Raise mode when a goroutine does storage I/O while it holds memlocks that the
// allowlist does not cover
type UnderLock struct {
	// Operation is the storage operation, read or write
	Operation string
	// Sections lists the uncovered sections, outermost first, in the form that Held returns
	Sections []string
}

// Error returns a sentence that lists the sections and the fix
func (e *UnderLock) Error() string {
	return fmt.Sprintf("Storage %s ran while this goroutine held in-memory locks: %s. Do the storage %s before taking the lock and "+
		"take the lock only for the in-memory part.", e.Operation, strings.Join(e.Sections, "; "), e.Operation)
}

// Lock is a mutual exclusion lock for in-memory state. It records the goroutine that holds it and the code that took it, so that
// Check can report storage I/O by the holder. Any goroutine may unlock a Lock that is not reentrant, like sync.Mutex. A reentrant
// Lock from Reentrant lets its holder take it again, and only the holder may unlock it. LockContext gives up when its context ends.
// The zero Lock is an unnamed, unlocked lock that is not reentrant. A Lock must not be copied after first use
type Lock struct {
	state
	// once makes slot on first use, so the zero Lock works
	once sync.Once
	// slot has room for one token. Taking the lock puts the token in, and the last Unlock takes it out
	slot chan struct{}
}

// token returns the lock channel and makes it on first use
func (l *Lock) token() chan struct{} {
	l.once.Do(func() { l.slot = make(chan struct{}, 1) })
	return l.slot
}

// state is the record that every memlock keeps. The tracks mutex guards every field except name and reentrant, which never change once a
// goroutine took the lock
type state struct {
	// name begins each section that the lock records
	name string
	// reentrant reports whether the holder may take the lock again
	reentrant bool
	// holder is the goroutine that holds the lock exclusively. The value counts only while depth is above zero
	holder int64
	// depth counts the open exclusive sections. It goes above one only when the holder of a reentrant lock takes it again
	depth int
	// readers counts the open read sections on an RW
	readers int
}

// New returns an unlocked Lock with the given name, which begins each section that the lock records
func New(name string) *Lock {
	return &Lock{state: state{name: name}}
}

// Reentrant returns an unlocked reentrant Lock with the given name. The goroutine that holds the lock may take it again, and the lock
// stays held until each Lock, LockContext and TryLock call has a matching Unlock
func Reentrant(name string) *Lock {
	return &Lock{state: state{name: name, reentrant: true}}
}

// Named gives a Lock that is a struct field, which New does not make, the name that begins each section it records. It is called where
// the struct is made, before any goroutine takes the lock
func (l *Lock) Named(name string) {
	l.name = name
}

// Lock takes the lock and records the calling goroutine and the code that called Lock. It waits while another goroutine holds the
// lock. A goroutine that holds a reentrant lock takes it again at once
func (l *Lock) Lock() {
	pc, g := site(), goid()
	if l.reentrant && again(&l.state, g, pc) {
		return
	}
	l.token() <- struct{}{}
	took(&l.state, g, pc, false)
}

// LockContext takes the lock like Lock, but returns ctx.Err() without the lock when ctx ends before the lock is free. A context that
// has ended already never takes the lock
func (l *Lock) LockContext(ctx context.Context) error {
	pc, g := site(), goid()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.reentrant && again(&l.state, g, pc) {
		return nil
	}
	select {
	case l.token() <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	took(&l.state, g, pc, false)
	return nil
}

// TryLock takes the lock when it is free, or when the calling goroutine holds a reentrant lock, and reports whether it did
func (l *Lock) TryLock() bool {
	pc, g := site(), goid()
	if l.reentrant && again(&l.state, g, pc) {
		return true
	}
	select {
	case l.token() <- struct{}{}:
	default:
		return false
	}
	took(&l.state, g, pc, false)
	return true
}

// Unlock undoes one Lock, LockContext or TryLock call. It panics when the lock is free, or when a goroutine other than the holder
// unlocks a reentrant lock. The panic leaves the lock and its records unchanged
func (l *Lock) Unlock() {
	var g int64
	if l.reentrant {
		g = goid()
	}
	if release(&l.state, g) {
		<-l.token()
	}
}

// Locked reports whether a goroutine holds the lock
func (l *Lock) Locked() bool {
	tracks.Lock()
	defer tracks.Unlock()
	return l.depth > 0
}

// String returns the lock name and state for debugging, such as memlock "routes" locked
func (l *Lock) String() string {
	if l.Locked() {
		return fmt.Sprintf("memlock %q locked", l.name)
	}
	return fmt.Sprintf("memlock %q unlocked", l.name)
}

// entry is one open section: a lock call that no unlock has closed
type entry struct {
	lock *state
	// pc identifies the code that took the lock. place resolves it to a file and a function
	pc uintptr
	// read marks a read section on an RW
	read bool
}

// tracks lists every goroutine's open sections by goroutine id, oldest first, and guards the state in every memlock
var tracks = struct {
	sync.Mutex
	by map[int64][]entry
}{by: map[int64][]entry{}}

// holding counts the open sections in tracks, so that Check and Held return at once while no goroutine holds a memlock
var holding atomic.Int64

// took opens a section for goroutine g and the code at pc, after the inner lock was taken
func took(l *state, g int64, pc uintptr, read bool) {
	tracks.Lock()
	defer tracks.Unlock()
	if read {
		l.readers++
	} else {
		l.holder, l.depth = g, 1
	}
	add(l, g, pc, read)
}

// again opens one more section on a reentrant lock when goroutine g holds the lock already, and reports whether it did
func again(l *state, g int64, pc uintptr) bool {
	tracks.Lock()
	defer tracks.Unlock()
	if l.depth == 0 || l.holder != g {
		return false
	}
	l.depth++
	add(l, g, pc, false)
	return true
}

// release closes an exclusive section on l and reports whether the lock is free after that, so that the caller unlocks the inner
// lock. For a reentrant lock, g is the calling goroutine and must be the holder. A misuse panics before release changes anything
func release(l *state, g int64) bool {
	tracks.Lock()
	defer tracks.Unlock()
	if l.depth == 0 {
		panic(fmt.Sprintf("memlock: unlock of lock %q, which is not locked", l.name))
	}
	if l.reentrant && l.holder != g {
		panic(fmt.Sprintf("memlock: unlock of reentrant lock %q by a goroutine that does not hold it", l.name))
	}
	drop(l, l.holder, false)
	if l.depth--; l.depth > 0 {
		return false
	}
	l.holder = 0
	return true
}

// add opens a section on l for goroutine g. The caller has tracks locked
func add(l *state, g int64, pc uintptr, read bool) {
	tracks.by[g] = append(tracks.by[g], entry{lock: l, pc: pc, read: read})
	holding.Add(1)
}

// drop closes the last section on l in the list for goroutine g, a read section or an exclusive section as read selects, and
// reports whether the list had such a section. The caller has tracks locked
func drop(l *state, g int64, read bool) bool {
	list := tracks.by[g]
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].lock != l || list[i].read != read {
			continue
		}
		if list = slices.Delete(list, i, i+1); len(list) == 0 {
			delete(tracks.by, g)
		} else {
			tracks.by[g] = list
		}
		holding.Add(-1)
		return true
	}
	return false
}

// goid returns the calling goroutine id from the first line that runtime.Stack writes, such as "goroutine 18 [running]:"
func goid() int64 {
	const prefix = "goroutine "
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	var id int64
	for i := len(prefix); i < n && '0' <= buf[i] && buf[i] <= '9'; i++ {
		id = id*10 + int64(buf[i]-'0')
	}
	return id
}

// site returns the program counter for the code that called the lock method, which calls site directly. Resolving the counter to a
// file and a function waits until Held or Check needs the section, so taking a lock skips symbol lookups
func site() uintptr {
	var pc [1]uintptr
	// Frame 0 is runtime.Callers, 1 is site, 2 is the lock method and 3 is the code that called the lock method
	runtime.Callers(3, pc[:])
	return pc[0]
}

// places caches place results by program counter. The keys are lock call sites in the program code, so the cache stays small
var places sync.Map

// place returns "<file>:<function>" for the code at pc
func place(pc uintptr) string {
	if known, ok := places.Load(pc); ok {
		return known.(string)
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	pkg, fn := split(frame.Function)
	text := file(frame.File, pkg) + ":" + fn
	places.Store(pc, text)
	return text
}

// root is the module folder on the machine that built the program, with a trailing slash. Sections show module files relative to
// root, so a section is the same on every machine
var root = rooted()

// rooted returns the module folder from this file's path, or an empty string when the path does not end in pkg/memlock/memlock.go
func rooted() string {
	_, self, _, _ := runtime.Caller(0)
	prefix, ok := strings.CutSuffix(filepath.ToSlash(self), "pkg/memlock/memlock.go")
	if !ok {
		return ""
	}
	return prefix
}

// file returns the name that a section uses for a source file: the path below root for a module file, otherwise the package path and
// the file name, such as sync/cond.go
func file(name, pkg string) string {
	name = filepath.ToSlash(name)
	if rest, ok := strings.CutPrefix(name, root); ok && root != "" {
		return rest
	}
	return pkg + "/" + path.Base(name)
}

// split cuts a function name from the runtime, such as example.com/m/internal/gateway.(*Route).Touch.func1, into the package path
// and the function within the package. The runtime escapes dots in the last path element, so the first dot after the last slash
// ends the package path
func split(full string) (pkg, fn string) {
	slash := strings.LastIndexByte(full, '/')
	dot := strings.IndexByte(full[slash+1:], '.')
	if dot < 0 {
		return "", full
	}
	return full[:slash+1+dot], full[slash+2+dot:]
}

// sections returns the open sections for goroutine g, oldest first
func sections(g int64) []string {
	tracks.Lock()
	list := slices.Clone(tracks.by[g])
	tracks.Unlock()
	if len(list) == 0 {
		return nil
	}
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = section(e.lock.name, e.pc)
	}
	return out
}

// section returns "<name> <file>:<function>" for a lock that the code at pc took, or "<file>:<function>" for an unnamed lock
func section(name string, pc uintptr) string {
	if name == "" {
		return place(pc)
	}
	return name + " " + place(pc)
}

// Held returns the calling goroutine's open sections, outermost first. Each memlock call that takes a lock opens a section, and the
// matching unlock closes the section. A section is "<lock name> <file>:<function>" for the code that took the lock, with the file
// relative to the module folder. allowlist.txt lists sections in the same form
func Held() []string {
	if holding.Load() == 0 {
		return nil
	}
	return sections(goid())
}

// Check reports storage I/O by the calling goroutine while it holds memlocks. The session store calls it at its read and write entry
// points with the operation, read or write. Check passes every section that allowlist.txt lists. For any other section, Raise mode
// returns an *UnderLock error, Warn mode logs one warning for each section on its first storage I/O and returns nil, and Off mode
// returns nil
func Check(operation string) error {
	if holding.Load() == 0 {
		return nil
	}
	m := Mode(mode.Load())
	if m == Off {
		return nil
	}
	var unknown []string
	for _, s := range sections(goid()) {
		if !allowed[s] {
			unknown = append(unknown, s)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	err := &UnderLock{Operation: operation, Sections: unknown}
	if m == Raise {
		return err
	}
	if fresh(unknown) {
		log.Warn().Str("operation", operation).Strs("sections", unknown).Strs("stack", stack()).Msg(err.Error())
	}
	return nil
}

// warned has the sections that Warn mode logged, so that each section warns once in a process
var warned = struct {
	sync.Mutex
	sections map[string]bool
}{sections: map[string]bool{}}

// fresh marks the sections as warned and reports whether any of them was new
func fresh(sections []string) bool {
	warned.Lock()
	defer warned.Unlock()
	added := false
	for _, s := range sections {
		if !warned.sections[s] {
			warned.sections[s], added = true, true
		}
	}
	return added
}

// stack returns up to 12 stack frames above Check, innermost first, each "<file>:<line> <function>"
func stack() []string {
	var pcs [12]uintptr
	// Frame 0 is runtime.Callers, 1 is stack, 2 is Check and 3 is the code that called Check
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	var out []string
	for {
		frame, more := frames.Next()
		if frame.Function != "" {
			pkg, fn := split(frame.Function)
			out = append(out, file(frame.File, pkg)+":"+strconv.Itoa(frame.Line)+" "+fn)
		}
		if !more || len(out) == len(pcs) {
			return out
		}
	}
}

// allowlist is the allowlist.txt text: one section per line for a critical section that still does storage I/O under its memlock,
// in the form that Held returns. Blank lines and lines that start with # are skipped
//
//go:embed allowlist.txt
var allowlist string

// allowed has the sections that allowlist.txt lists
var allowed = parse(allowlist)

// parse returns the sections in a list text: every line with the surrounding space trimmed, except blank lines and lines that start
// with #
func parse(text string) map[string]bool {
	set := map[string]bool{}
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			set[line] = true
		}
	}
	return set
}
