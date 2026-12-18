// Package memlock provides in-memory locks that track the owning goroutine and acquisition call sites so storage I/O entry points can detect
// blocking I/O performed under an in-memory lock.
//
// Callers should complete storage I/O before acquiring a memlock. Test binaries default to Raise mode (returning *UnderLock), while other
// binaries default to Warn mode. allowlist.txt is empty and enforced by tests.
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

// Mode controls how Check behaves when storage I/O runs under an active memlock.
type Mode int32

const (
	// Warn logs one warning per section on first storage I/O and allows the call.
	Warn Mode = iota
	// Raise causes Check to return an *UnderLock error.
	Raise
	// Off disables memlock checking.
	Off
)

// String returns the mode name ("warn", "raise", or "off").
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

// mode stores the active Mode (Raise in test binaries, Warn otherwise), made on first use.
var mode = sync.OnceValue(begin)

// begin returns Raise in test binaries and Warn otherwise.
func begin() *atomic.Int32 {
	start := new(atomic.Int32)
	if testing.Testing() {
		start.Store(int32(Raise))
	}
	return start
}

// SetMode updates the global Check mode and returns the previous mode.
func SetMode(m Mode) Mode {
	return Mode(mode().Swap(int32(m)))
}

// UnderLock is returned by Check in Raise mode when storage I/O runs under unlisted memlocks.
type UnderLock struct {
	// Operation is the storage operation ("read" or "write").
	Operation string
	// Sections lists the active non-allowlisted lock sections, outermost first.
	Sections []string
}

// Error formats the UnderLock error with offending sections and remediation advice.
func (e *UnderLock) Error() string {
	return fmt.Sprintf("Storage %s ran while holding in-memory locks: %s. Complete the storage %s before acquiring the lock.",
		e.Operation, strings.Join(e.Sections, "; "), e.Operation)
}

// Lock is a mutual exclusion lock for in-memory state that tracks its owning goroutine and acquisition site. A zero Lock is ready to use
// and must not be copied after first use.
type Lock struct {
	state
	// once initializes slot lazily.
	once sync.Once
	// slot is a 1-buffered channel used as the mutex token.
	slot chan struct{}
}

// token lazily initializes and returns l.slot.
func (l *Lock) token() chan struct{} {
	l.once.Do(func() { l.slot = make(chan struct{}, 1) })
	return l.slot
}

// state tracks lock ownership and recursion depth, guarded by tracks.
type state struct {
	// name prefixes sections recorded for this lock.
	name string
	// reentrant allows the owning goroutine to re-acquire the lock.
	reentrant bool
	// holder is the goroutine ID owning the lock while depth > 0.
	holder int64
	// depth counts nested acquisitions of a reentrant lock.
	depth int
	// readers counts active read locks on an RW.
	readers int
}

// New returns an unlocked Lock with the given name.
func New(name string) *Lock {
	return &Lock{state: state{name: name}}
}

// Reentrant returns an unlocked reentrant Lock with the given name.
func Reentrant(name string) *Lock {
	return &Lock{state: state{name: name, reentrant: true}}
}

// Named sets the name of a zero-value lock safely under tracks.
func (s *state) Named(name string) {
	tracks.Lock()
	s.name = name
	tracks.Unlock()
}

// checkSelfLock panics when a non-reentrant lock is re-acquired by its owning goroutine without cancellation.
func checkSelfLock(s *state, g int64) {
	tracks.Lock()
	selfHeld := !s.reentrant && s.depth > 0 && s.holder == g
	name := s.name
	tracks.Unlock()
	if selfHeld {
		panic(fmt.Sprintf("memlock: non-reentrant self-deadlock on %q", name))
	}
}

// checkSelfWriteLock panics if goroutine g already owns a write or read lock on s.
func checkSelfWriteLock(s *state, g int64) {
	tracks.Lock()
	writeHeld := s.depth > 0 && s.holder == g
	readHeld := false
	if !writeHeld {
		for _, e := range tracks.by[g] {
			if e.lock == s && e.read {
				readHeld = true
				break
			}
		}
	}
	name := s.name
	tracks.Unlock()
	switch {
	case writeHeld:
		panic(fmt.Sprintf("memlock: non-reentrant self-deadlock on %q", name))
	case readHeld:
		panic(fmt.Sprintf("memlock: write lock while owning read lock on %q", name))
	}
}

// Lock acquires the lock and records the caller goroutine and site.
// A goroutine must not wait on a non-reentrant lock it already owns even if another goroutine will release it.
func (l *Lock) Lock() {
	pc, g := site(), goid()
	if l.reentrant && again(&l.state, g, pc) {
		return
	}
	checkSelfLock(&l.state, g)
	l.token() <- struct{}{}
	took(&l.state, g, pc, false)
}

// LockContext acquires the lock or returns ctx.Err() if ctx is canceled first.
// When ctx cannot be canceled, a goroutine must not wait on a non-reentrant lock it already owns.
func (l *Lock) LockContext(ctx context.Context) error {
	pc, g := site(), goid()
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.reentrant && again(&l.state, g, pc) {
		return nil
	}
	if ctx.Done() == nil {
		checkSelfLock(&l.state, g)
	}
	select {
	case l.token() <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	took(&l.state, g, pc, false)
	return nil
}

// TryLock acquires the lock without blocking and reports whether it succeeded.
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

// Unlock releases one lock acquisition, panicking if unlocked or called by a non-owner on a reentrant lock.
func (l *Lock) Unlock() {
	var g int64
	if l.reentrant {
		g = goid()
	}
	if release(&l.state, g) {
		<-l.token()
	}
}

// UnlockIfHeld releases every acquisition of l held by the calling goroutine and returns how many were released; a lock held by another
// goroutine or not held at all is left alone.
func (l *Lock) UnlockIfHeld() int {
	n := unheld(&l.state, goid())
	if n > 0 {
		<-l.token()
	}
	return n
}

// Locked reports whether the lock is currently acquired.
func (l *Lock) Locked() bool {
	tracks.Lock()
	defer tracks.Unlock()
	return l.depth > 0
}

// String returns a human-readable lock status.
func (l *Lock) String() string {
	tracks.Lock()
	locked, name := l.depth > 0, l.name
	tracks.Unlock()
	if locked {
		return fmt.Sprintf("memlock %q locked", name)
	}
	return fmt.Sprintf("memlock %q unlocked", name)
}

// entry represents an active lock acquisition.
type entry struct {
	lock *state
	// pc is the acquisition call site program counter.
	pc uintptr
	// read indicates a read lock on an RW.
	read bool
}

// tracks guards state fields and maps goroutine IDs to active lock entries. The map is made on the first lock taken.
var tracks struct {
	sync.Mutex
	by map[int64][]entry
}

// holding counts active lock entries across all goroutines for fast-path checks.
var holding atomic.Int64

// took records a lock acquisition in tracks.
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

// again increments depth for a reentrant lock already owned by g.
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

// release closes an exclusive lock entry and reports whether the underlying lock is now free.
func release(l *state, g int64) bool {
	tracks.Lock()
	defer tracks.Unlock()
	if l.depth == 0 {
		panic(fmt.Sprintf("memlock: unlock of unlocked lock %q", l.name))
	}
	if l.reentrant && l.holder != g {
		panic(fmt.Sprintf("memlock: unlock of reentrant lock %q by non-owner goroutine", l.name))
	}
	drop(l, l.holder, false)
	if l.depth--; l.depth > 0 {
		return false
	}
	l.holder = 0
	return true
}

// unheld closes every exclusive entry g holds on l and returns how many it closed, or 0 when g does not own l.
func unheld(l *state, g int64) int {
	tracks.Lock()
	defer tracks.Unlock()
	if l.depth == 0 || l.holder != g {
		return 0
	}
	n := l.depth
	for range n {
		drop(l, g, false)
	}
	l.holder, l.depth = 0, 0
	return n
}

// add appends an entry to tracks for goroutine g (caller must lock tracks).
func add(l *state, g int64, pc uintptr, read bool) {
	if tracks.by == nil {
		tracks.by = map[int64][]entry{}
	}
	tracks.by[g] = append(tracks.by[g], entry{lock: l, pc: pc, read: read})
	holding.Add(1)
}

// drop removes the most recent matching entry on l for goroutine g (caller must lock tracks).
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

// goid parses the current goroutine ID from runtime.Stack.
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

// site captures the caller's program counter for lazy symbol resolution.
func site() uintptr {
	var pc [1]uintptr
	// Skip runtime.Callers, site, and the lock wrapper.
	runtime.Callers(3, pc[:])
	return pc[0]
}

// places caches resolved "<file>:<function>" strings by program counter.
var places sync.Map

// place resolves pc to "<file>:<function>".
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

// root is the repository root path prefix used to normalize file paths, read on first use.
var root = sync.OnceValue(rooted)

// rooted returns the repository root prefix from this file's path.
func rooted() string {
	_, self, _, _ := runtime.Caller(0)
	prefix, ok := strings.CutSuffix(filepath.ToSlash(self), "pkg/memlock/memlock.go")
	if !ok {
		return ""
	}
	return prefix
}

// file formats a source file path relative to root or its package path.
func file(name, pkg string) string {
	name = filepath.ToSlash(name)
	prefix := root()
	if rest, ok := strings.CutPrefix(name, prefix); ok && prefix != "" {
		return rest
	}
	return pkg + "/" + path.Base(name)
}

// split separates a runtime function name into package path and function name, ignoring slashes inside generic type parameters.
func split(full string) (pkg, fn string) {
	depth, slash := 0, -1
	for i := 0; i < len(full); i++ {
		switch full[i] {
		case '[':
			depth++
		case ']':
			depth = max(depth-1, 0)
		case '/':
			if depth == 0 {
				slash = i
			}
		}
	}
	dot := strings.IndexByte(full[slash+1:], '.')
	if dot < 0 {
		return "", full
	}
	return full[:slash+1+dot], full[slash+2+dot:]
}

// sections returns active section strings for goroutine g, oldest first.
func sections(g int64) []string {
	type snapshot struct {
		name string
		pc   uintptr
	}
	tracks.Lock()
	raw := tracks.by[g]
	if len(raw) == 0 {
		tracks.Unlock()
		return nil
	}
	list := make([]snapshot, len(raw))
	for i, e := range raw {
		list[i] = snapshot{name: e.lock.name, pc: e.pc}
	}
	tracks.Unlock()
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = section(e.name, e.pc)
	}
	return out
}

// section formats a lock name and call site.
func section(name string, pc uintptr) string {
	if name == "" {
		return place(pc)
	}
	return name + " " + place(pc)
}

// Held returns the calling goroutine's active lock sections, outermost first.
func Held() []string {
	if holding.Load() == 0 {
		return nil
	}
	return sections(goid())
}

// Check verifies that no unlisted memlocks are active during a storage operation ("read" or "write"), returning *UnderLock in Raise mode or
// logging once per section in Warn mode.
func Check(operation string) error {
	if holding.Load() == 0 {
		return nil
	}
	m := Mode(mode().Load())
	if m == Off {
		return nil
	}
	var unknown []string
	known := allowed()
	for _, s := range sections(goid()) {
		if !known[s] {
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

// warned tracks sections that already logged a warning in Warn mode. The map is made on the first warning.
var warned struct {
	sync.Mutex
	sections map[string]bool
}

// fresh records sections as warned and reports whether any were newly added.
func fresh(sections []string) bool {
	warned.Lock()
	defer warned.Unlock()
	if warned.sections == nil {
		warned.sections = map[string]bool{}
	}
	added := false
	for _, s := range sections {
		if !warned.sections[s] {
			warned.sections[s], added = true, true
		}
	}
	return added
}

// stack returns up to 12 stack frames above Check.
func stack() []string {
	var pcs [12]uintptr
	// Skip runtime.Callers, stack, and Check.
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

// allowlist embeds allowlist.txt entries.
//
//go:embed allowlist.txt
var allowlist string

// allowed stores the parsed allowlist sections, parsed on first use.
var allowed = sync.OnceValue(func() map[string]bool { return parse(allowlist) })

// parse extracts non-empty, non-comment lines from allowlist text.
func parse(text string) map[string]bool {
	set := map[string]bool{}
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			set[line] = true
		}
	}
	return set
}
