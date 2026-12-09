package memlock

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// here is the path to this file below the module folder, the form that sections use
const here = "pkg/memlock/memlock_test.go"

// readUnder runs a storage read check while it holds the lock
func readUnder(l *Lock) error {
	l.Lock()
	defer l.Unlock()
	return Check("read")
}

// moded sets the mode for the test and restores the previous mode when the test ends
func moded(t *testing.T, m Mode) {
	t.Helper()
	was := SetMode(m)
	t.Cleanup(func() { SetMode(was) })
}

// listed replaces the allowlist with the sections until the test ends
func listed(t *testing.T, sections ...string) {
	t.Helper()
	was := allowed
	allowed = map[string]bool{}
	for _, s := range sections {
		allowed[s] = true
	}
	t.Cleanup(func() { allowed = was })
}

// logged captures the log until the test ends and clears the warned sections, so every section warns again
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.WarnLevel)
	t.Cleanup(func() { log.Logger = was })
	warned.Lock()
	warned.sections = map[string]bool{}
	warned.Unlock()
	return &out
}

// warnings counts the warnings about storage I/O under memlocks in the captured log
func warnings(out *bytes.Buffer) int {
	return strings.Count(out.String(), "ran while this goroutine held in-memory locks")
}

// panics reports whether f panics
func panics(f func()) (did bool) {
	defer func() { did = recover() != nil }()
	f()
	return false
}

// holds fails the test when the sections that the calling goroutine holds differ from want
func holds(t *testing.T, want ...string) {
	t.Helper()
	if held := Held(); !slices.Equal(held, want) {
		t.Fatalf("the goroutine has open sections %q, want %q", held, want)
	}
}

// A test binary starts in Raise mode, so a test that does storage I/O under a memlock fails
func TestATestBinaryStartsInRaiseMode(t *testing.T) {
	was := SetMode(Off)
	SetMode(was)
	if was != Raise {
		t.Fatalf("a test binary starts in %s mode", was)
	}
}

// Storage I/O under a memlock fails in Raise mode with an error that lists the section that took the lock. The same read with no
// memlock held passes
func TestStorageIOUnderAMemlockFailsInRaiseMode(t *testing.T) {
	moded(t, Raise)
	err := readUnder(Reentrant("stream"))
	var under *UnderLock
	if !errors.As(err, &under) {
		t.Fatalf("a read under a memlock returned %v", err)
	}
	section := "stream " + here + ":readUnder"
	if under.Operation != "read" || !slices.Equal(under.Sections, []string{section}) {
		t.Fatalf("the error has operation %q and sections %q", under.Operation, under.Sections)
	}
	if want := "Storage read ran while this goroutine held in-memory locks: " + section + ". "; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("the error is %q, want it to start with %q", err, want)
	}
	if err := Check("read"); err != nil {
		t.Fatalf("a read with no memlock held returned %v", err)
	}
}

// Each Lock call on a reentrant memlock opens a section for the code that called Lock. Unlocking the inner lock keeps the outer
// section, and unlocking the outer lock closes every section
func TestEachLockOpensASectionForTheCodeThatTookIt(t *testing.T) {
	moded(t, Raise)
	l := Reentrant("stream")
	outer := "stream " + here + ":TestEachLockOpensASectionForTheCodeThatTookIt"
	l.Lock()
	func() {
		l.Lock()
		holds(t, outer, outer+".func1")
		l.Unlock()
	}()
	holds(t, outer)
	l.Unlock()
	holds(t)
	if err := Check("read"); err != nil {
		t.Fatalf("a read after every unlock returned %v", err)
	}
}

// An allowlisted section is known debt and passes in Raise mode. An unlisted section around it still fails, and the error lists
// only the unlisted section
func TestAnAllowlistedSectionIsKnownDebt(t *testing.T) {
	moded(t, Raise)
	listed(t, "routes "+here+":readUnder")
	if err := readUnder(New("routes")); err != nil {
		t.Fatalf("a read in an allowlisted section returned %v", err)
	}
	outer := New("stream")
	outer.Lock()
	defer outer.Unlock()
	var under *UnderLock
	if err := readUnder(New("routes")); !errors.As(err, &under) ||
		!slices.Equal(under.Sections, []string{"stream " + here + ":TestAnAllowlistedSectionIsKnownDebt"}) {
		t.Fatalf("a read in an allowlisted section under an unlisted lock returned %v", err)
	}
}

// Warn mode lets every read run and logs one warning for the section, on its first read, with the operation, the sections and the
// stack
func TestWarnModeWarnsOncePerSection(t *testing.T) {
	moded(t, Warn)
	out := logged(t)
	l := Reentrant("stream")
	for range 2 {
		if err := readUnder(l); err != nil {
			t.Fatalf("a read under a memlock in Warn mode returned %v", err)
		}
	}
	if n := warnings(out); n != 1 {
		t.Fatalf("two reads in one section logged %d warnings:\n%s", n, out)
	}
	for _, want := range []string{`"operation":"read"`, `"sections":["stream ` + here + `:readUnder"]`, `"stack":["` + here + `:`,
		` readUnder"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the warning lacks %s:\n%s", want, out)
		}
	}
}

// Another goroutine's memlock does not count for the calling goroutine, so a write passes in Raise mode
func TestAnotherGoroutinesLockIsNotThisGoroutines(t *testing.T) {
	moded(t, Raise)
	l := Reentrant("stream")
	held, done, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		l.Lock()
		defer l.Unlock()
		close(held)
		<-done
	}()
	defer func() {
		close(done)
		<-finished
	}()
	<-held
	holds(t)
	if err := Check("write"); err != nil {
		t.Fatalf("a write while another goroutine holds a memlock returned %v", err)
	}
}

// The shipped allowlist has no entries. icebath has no known storage I/O under a memlock and the list may only shrink, so a section
// that does storage I/O under its lock gets a fix that reads before locking, never a new line
func TestTheShippedAllowlistHasNoEntries(t *testing.T) {
	if entries := parse(allowlist); len(entries) != 0 {
		t.Fatalf("allowlist.txt lists %q", slices.Sorted(maps.Keys(entries)))
	}
}

// The allowlist text gives one section per line with the surrounding space trimmed, and skips blank lines and comment lines
func TestAllowlistLinesAreTrimmedSections(t *testing.T) {
	got := parse("# known debt\n\n  routes internal/gateway/route.go:(*Route).Touch  \r\nstream pkg/a/a.go:f\n#stream pkg/b/b.go:g\n" +
		"   # indented note\n")
	want := map[string]bool{"routes internal/gateway/route.go:(*Route).Touch": true, "stream pkg/a/a.go:f": true}
	if !maps.Equal(got, want) {
		t.Fatalf("the allowlist text gave %v, want %v", got, want)
	}
}

// Unlocking a memlock out of order drops only that lock's section. Unlocking it again panics and keeps the other section
func TestOutOfOrderUnlockKeepsTheOtherSection(t *testing.T) {
	outer, inner := New("stream"), New("stream")
	takeOuter := func() { outer.Lock() }
	takeInner := func() { inner.Lock() }
	takeOuter()
	takeInner()
	section := "stream " + here + ":TestOutOfOrderUnlockKeepsTheOtherSection.func2"
	outer.Unlock()
	holds(t, section)
	if !panics(outer.Unlock) {
		t.Fatal("unlocking a free memlock did not panic")
	}
	holds(t, section)
	inner.Unlock()
	holds(t)
}

// Nested unlisted sections each warn once: the outer section on the first read, the inner section on the first read inside it, and
// neither section again
func TestNestedUnlistedSectionsEachWarnOnce(t *testing.T) {
	moded(t, Warn)
	out := logged(t)
	outer, inner := Reentrant("stream"), Reentrant("routes")
	read := func() {
		if err := Check("read"); err != nil {
			t.Fatalf("a read in Warn mode returned %v", err)
		}
	}
	innerRead := func() {
		inner.Lock()
		defer inner.Unlock()
		read()
	}
	outer.Lock()
	read()
	innerRead()
	innerRead()
	outer.Unlock()
	if n := warnings(out); n != 2 {
		t.Fatalf("two nested sections logged %d warnings:\n%s", n, out)
	}
}

// Off mode skips the check and logs nothing, and Held still lists the sections
func TestOffModeSkipsTheCheck(t *testing.T) {
	moded(t, Off)
	out := logged(t)
	l := New("stream")
	l.Lock()
	defer l.Unlock()
	holds(t, "stream "+here+":TestOffModeSkipsTheCheck")
	if err := Check("write"); err != nil || warnings(out) != 0 {
		t.Fatalf("a write in Off mode returned %v and logged %q", err, out.String())
	}
}

// Only the holder unlocks a reentrant memlock: an unlock from another goroutine panics and changes nothing. The holder takes the lock
// again with TryLock, and unlocking the free lock panics
func TestOnlyTheHolderUnlocksAReentrantMemlock(t *testing.T) {
	l := Reentrant("stream")
	section := "stream " + here + ":TestOnlyTheHolderUnlocksAReentrantMemlock"
	l.Lock()
	panicked := make(chan bool)
	go func() { panicked <- panics(l.Unlock) }()
	if !<-panicked {
		t.Fatal("another goroutine unlocked a reentrant memlock")
	}
	if !l.Locked() {
		t.Fatal("an unlock from another goroutine freed a reentrant memlock")
	}
	holds(t, section)
	if !l.TryLock() {
		t.Fatal("the holder could not take its reentrant memlock again")
	}
	holds(t, section, section)
	l.Unlock()
	l.Unlock()
	if l.Locked() {
		t.Fatal("a reentrant memlock stayed locked after the holder unlocked it twice")
	}
	holds(t)
	if !panics(l.Unlock) {
		t.Fatal("unlocking a free reentrant memlock did not panic")
	}
}

// LockContext gives up with the context error when its context ends first, and the goroutine then has no new section. Otherwise it
// waits for a held lock, and it takes a reentrant lock again at once for its holder
func TestLockContextGivesUpWhenTheContextEnds(t *testing.T) {
	l := New("stream")
	section := "stream " + here + ":TestLockContextGivesUpWhenTheContextEnds"
	l.Lock()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.LockContext(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("taking a held memlock with an ended context returned %v", err)
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := l.LockContext(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("taking a held memlock past the deadline returned %v", err)
	}
	holds(t, section)
	got := make(chan []string)
	go func() {
		if err := l.LockContext(context.Background()); err != nil {
			got <- []string{err.Error()}
			return
		}
		held := Held()
		l.Unlock()
		got <- held
	}()
	l.Unlock()
	if held, want := <-got, []string{section + ".func1"}; !slices.Equal(held, want) {
		t.Fatalf("a goroutine that waited with LockContext has open sections %q, want %q", held, want)
	}
	r := Reentrant("routes")
	r.Lock()
	if err := r.LockContext(context.Background()); err != nil {
		t.Fatalf("the holder could not take its reentrant memlock again with LockContext: %v", err)
	}
	holds(t, "routes "+here+":TestLockContextGivesUpWhenTheContextEnds", "routes "+here+":TestLockContextGivesUpWhenTheContextEnds")
	r.Unlock()
	r.Unlock()
	if r.Locked() || l.Locked() {
		t.Fatal("a memlock stayed locked after every unlock")
	}
}

// Any goroutine may unlock a plain memlock, like sync.Mutex, and the unlock drops the section from the goroutine that took the lock
func TestAnyGoroutineMayUnlockAPlainMemlock(t *testing.T) {
	l := New("stream")
	locked, unlocked, seen := make(chan struct{}), make(chan struct{}), make(chan []string)
	go func() {
		l.Lock()
		close(locked)
		<-unlocked
		seen <- Held()
	}()
	<-locked
	l.Unlock()
	close(unlocked)
	if held := <-seen; len(held) != 0 {
		t.Fatalf("the goroutine that took the memlock still has open sections %q after another goroutine unlocked it", held)
	}
	if !l.TryLock() {
		t.Fatal("a plain memlock stayed locked after another goroutine unlocked it")
	}
	l.Unlock()
}

// An RW opens a section for each read lock and each write lock, releases a read lock from any goroutine, and panics on an unlock
// with no matching lock
func TestRWLocksOpenSections(t *testing.T) {
	moded(t, Raise)
	l := NewRW("routes")
	section := "routes " + here + ":TestRWLocksOpenSections"
	l.RLock()
	l.RLocker().Lock()
	holds(t, section, section)
	var under *UnderLock
	if err := Check("read"); !errors.As(err, &under) || len(under.Sections) != 2 {
		t.Fatalf("a read under two read locks returned %v", err)
	}
	if l.TryLock() {
		t.Fatal("a write lock was taken while read locks remained")
	}
	if !l.TryRLock() {
		t.Fatal("a third read lock was refused")
	}
	l.RLocker().Unlock()
	l.RUnlock()
	released := make(chan struct{})
	go func() {
		l.RUnlock()
		close(released)
	}()
	<-released
	holds(t)
	if l.Locked() {
		t.Fatal("an RW stayed locked after every read lock was released")
	}
	if !panics(l.RUnlock) {
		t.Fatal("a read unlock on a free RW did not panic")
	}
	l.Lock()
	holds(t, section)
	if l.TryRLock() {
		t.Fatal("a read lock was taken during a write lock")
	}
	l.Unlock()
	if !panics(l.Unlock) {
		t.Fatal("unlocking a free RW did not panic")
	}
	holds(t)
}

// Modes and locks have readable names
func TestModesAndLocksHaveNames(t *testing.T) {
	for m, want := range map[Mode]string{Warn: "warn", Raise: "raise", Off: "off", Mode(7): "mode 7"} {
		if got := m.String(); got != want {
			t.Errorf("mode %d is named %q, want %q", int(m), got, want)
		}
	}
	l, rw := New("stream"), NewRW("routes")
	if got := l.String(); got != `memlock "stream" unlocked` {
		t.Errorf("a free Lock is %q", got)
	}
	l.Lock()
	if got := l.String(); got != `memlock "stream" locked` {
		t.Errorf("a held Lock is %q", got)
	}
	l.Unlock()
	rw.RLock()
	rw.RLock()
	if got := rw.String(); got != `memlock "routes" read-locked 2 times` {
		t.Errorf("an RW with two read locks is %q", got)
	}
	rw.RUnlock()
	rw.RUnlock()
	rw.Lock()
	if got := rw.String(); got != `memlock "routes" locked` {
		t.Errorf("an RW with a write lock is %q", got)
	}
	rw.Unlock()
	if got := rw.String(); got != `memlock "routes" unlocked` {
		t.Errorf("a free RW is %q", got)
	}
}
