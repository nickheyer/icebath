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

// here is the relative path to this file used in section identifiers.
const here = "pkg/memlock/memlock_test.go"

// readUnder runs Check("read") while locking l.
func readUnder(l *Lock) error {
	l.Lock()
	defer l.Unlock()
	return Check("read")
}

// moded sets the Check mode for the duration of t.
func moded(t *testing.T, m Mode) {
	t.Helper()
	was := SetMode(m)
	t.Cleanup(func() { SetMode(was) })
}

// listed overrides the allowlist for the duration of t.
func listed(t *testing.T, sections ...string) {
	t.Helper()
	set := allowed()
	was := maps.Clone(set)
	clear(set)
	for _, s := range sections {
		set[s] = true
	}
	t.Cleanup(func() {
		clear(set)
		maps.Copy(set, was)
	})
}

// logged captures warning logs and resets warned sections for t.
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

// warnings counts memlock warnings in the captured log buffer.
func warnings(out *bytes.Buffer) int {
	return strings.Count(out.String(), "ran while holding in-memory locks")
}

// panics reports whether f panics.
func panics(f func()) (did bool) {
	defer func() { did = recover() != nil }()
	f()
	return false
}

// holds fails t if Held() differs from want.
func holds(t *testing.T, want ...string) {
	t.Helper()
	if held := Held(); !slices.Equal(held, want) {
		t.Fatalf("Held() = %q, want %q", held, want)
	}
}

// TestATestBinaryStartsInRaiseMode verifies that test binaries default to Raise mode.
func TestATestBinaryStartsInRaiseMode(t *testing.T) {
	was := SetMode(Off)
	SetMode(was)
	if was != Raise {
		t.Fatalf("initial mode = %s, want raise", was)
	}
}

// TestStorageIOUnderAMemlockFailsInRaiseMode verifies that Raise mode fails storage I/O under a lock and passes when unlocked.
func TestStorageIOUnderAMemlockFailsInRaiseMode(t *testing.T) {
	moded(t, Raise)
	err := readUnder(Reentrant("stream"))
	var under *UnderLock
	if !errors.As(err, &under) {
		t.Fatalf("read under lock returned %v, want *UnderLock", err)
	}
	section := "stream " + here + ":readUnder"
	if under.Operation != "read" || !slices.Equal(under.Sections, []string{section}) {
		t.Fatalf("UnderLock = {Operation:%q, Sections:%q}", under.Operation, under.Sections)
	}
	if want := "Storage read ran while holding in-memory locks: " + section + ". "; !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("err = %q, want prefix %q", err, want)
	}
	if err := Check("read"); err != nil {
		t.Fatalf("unlocked Check(read) returned %v", err)
	}
}

// TestEachLockOpensASectionForTheCodeThatTookIt verifies nested reentrant lock section tracking.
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
		t.Fatalf("Check(read) after unlock returned %v", err)
	}
}

// TestAnAllowlistedSectionIsKnownDebt verifies that allowlisted sections pass while unlisted outer sections still fail.
func TestAnAllowlistedSectionIsKnownDebt(t *testing.T) {
	moded(t, Raise)
	listed(t, "routes "+here+":readUnder")
	if err := readUnder(New("routes")); err != nil {
		t.Fatalf("read in allowlisted section returned %v", err)
	}
	outer := New("stream")
	outer.Lock()
	defer outer.Unlock()
	var under *UnderLock
	if err := readUnder(New("routes")); !errors.As(err, &under) ||
		!slices.Equal(under.Sections, []string{"stream " + here + ":TestAnAllowlistedSectionIsKnownDebt"}) {
		t.Fatalf("read under unlisted outer lock returned %v", err)
	}
}

// TestWarnModeWarnsOncePerSection verifies that Warn mode allows I/O and logs once per section.
func TestWarnModeWarnsOncePerSection(t *testing.T) {
	moded(t, Warn)
	out := logged(t)
	l := Reentrant("stream")
	for range 2 {
		if err := readUnder(l); err != nil {
			t.Fatalf("read in Warn mode returned %v", err)
		}
	}
	if n := warnings(out); n != 1 {
		t.Fatalf("logged %d warnings for two reads in one section, want 1:\n%s", n, out)
	}
	for _, want := range []string{`"operation":"read"`, `"sections":["stream ` + here + `:readUnder"]`, `"stack":["` + here + `:`,
		` readUnder"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warning missing %s:\n%s", want, out)
		}
	}
}

// TestAnotherGoroutinesLockIsNotThisGoroutines verifies that memlock tracking is scoped per goroutine.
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
		t.Fatalf("Check(write) returned %v while another goroutine owned lock", err)
	}
}

// TestTheShippedAllowlistHasNoEntries verifies that allowlist.txt is empty.
func TestTheShippedAllowlistHasNoEntries(t *testing.T) {
	if entries := parse(allowlist); len(entries) != 0 {
		t.Fatalf("allowlist.txt is not empty: %q", slices.Sorted(maps.Keys(entries)))
	}
}

// TestAllowlistLinesAreTrimmedSections verifies allowlist comment and whitespace parsing.
func TestAllowlistLinesAreTrimmedSections(t *testing.T) {
	got := parse("# known debt\n\n  routes internal/gateway/route.go:(*Route).Touch  \r\nstream pkg/a/a.go:f\n#stream pkg/b/b.go:g\n" +
		"   # indented note\n")
	want := map[string]bool{"routes internal/gateway/route.go:(*Route).Touch": true, "stream pkg/a/a.go:f": true}
	if !maps.Equal(got, want) {
		t.Fatalf("parse() = %v, want %v", got, want)
	}
}

// TestOutOfOrderUnlockKeepsTheOtherSection verifies out-of-order unlocking and double-unlock panics.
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
		t.Fatal("expected panic on unlocking unlocked lock")
	}
	holds(t, section)
	inner.Unlock()
	holds(t)
}

// TestNestedUnlistedSectionsEachWarnOnce verifies deduplicated warnings across nested sections.
func TestNestedUnlistedSectionsEachWarnOnce(t *testing.T) {
	moded(t, Warn)
	out := logged(t)
	outer, inner := Reentrant("stream"), Reentrant("routes")
	read := func() {
		if err := Check("read"); err != nil {
			t.Fatalf("Check(read) in Warn mode returned %v", err)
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
		t.Fatalf("logged %d warnings for two nested sections, want 2:\n%s", n, out)
	}
}

// TestOffModeSkipsTheCheck verifies that Off mode skips Check while Held still tracks sections.
func TestOffModeSkipsTheCheck(t *testing.T) {
	moded(t, Off)
	out := logged(t)
	l := New("stream")
	l.Lock()
	defer l.Unlock()
	holds(t, "stream "+here+":TestOffModeSkipsTheCheck")
	if err := Check("write"); err != nil || warnings(out) != 0 {
		t.Fatalf("Check(write) in Off mode returned err=%v, warnings=%q", err, out.String())
	}
}

// TestOnlyTheHolderUnlocksAReentrantMemlock verifies reentrant lock ownership checks and TryLock.
func TestOnlyTheHolderUnlocksAReentrantMemlock(t *testing.T) {
	l := Reentrant("stream")
	section := "stream " + here + ":TestOnlyTheHolderUnlocksAReentrantMemlock"
	l.Lock()
	panicked := make(chan bool)
	go func() { panicked <- panics(l.Unlock) }()
	if !<-panicked {
		t.Fatal("expected panic when non-owner unlocked reentrant lock")
	}
	if !l.Locked() {
		t.Fatal("reentrant lock was unlocked by non-owner")
	}
	holds(t, section)
	if !l.TryLock() {
		t.Fatal("owner TryLock() failed on reentrant lock")
	}
	holds(t, section, section)
	l.Unlock()
	l.Unlock()
	if l.Locked() {
		t.Fatal("reentrant lock remained locked after matching unlocks")
	}
	holds(t)
	if !panics(l.Unlock) {
		t.Fatal("expected panic on unlocking free reentrant lock")
	}
}

// TestLockContextGivesUpWhenTheContextEnds verifies LockContext cancellation, blocking, and reentrancy.
func TestLockContextGivesUpWhenTheContextEnds(t *testing.T) {
	l := New("stream")
	section := "stream " + here + ":TestLockContextGivesUpWhenTheContextEnds"
	l.Lock()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.LockContext(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext(canceled) = %v, want context.Canceled", err)
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := l.LockContext(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockContext(timeout) = %v, want context.DeadlineExceeded", err)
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
		t.Fatalf("waiting goroutine Held() = %q, want %q", held, want)
	}
	r := Reentrant("routes")
	r.Lock()
	if err := r.LockContext(context.Background()); err != nil {
		t.Fatalf("reentrant LockContext() failed: %v", err)
	}
	holds(t, "routes "+here+":TestLockContextGivesUpWhenTheContextEnds", "routes "+here+":TestLockContextGivesUpWhenTheContextEnds")
	r.Unlock()
	r.Unlock()
	if r.Locked() || l.Locked() {
		t.Fatal("lock remained locked after unlocking")
	}
}

// TestAnyGoroutineMayUnlockAPlainMemlock verifies cross-goroutine unlock for non-reentrant Locks.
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
		t.Fatalf("acquiring goroutine still has Held() = %q after unlock", held)
	}
	if !l.TryLock() {
		t.Fatal("plain lock remained locked after cross-goroutine unlock")
	}
	l.Unlock()
}

// TestRWLocksOpenSections verifies RW read/write section tracking and unlock panics.
func TestRWLocksOpenSections(t *testing.T) {
	moded(t, Raise)
	l := NewRW("routes")
	section := "routes " + here + ":TestRWLocksOpenSections"
	l.RLock()
	l.RLocker().Lock()
	holds(t, section, section)
	var under *UnderLock
	if err := Check("read"); !errors.As(err, &under) || len(under.Sections) != 2 {
		t.Fatalf("Check(read) under two read locks = %v", err)
	}
	if l.TryLock() {
		t.Fatal("TryLock() succeeded while read locks were active")
	}
	if !l.TryRLock() {
		t.Fatal("TryRLock() failed while read locks were active")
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
		t.Fatal("RW remained locked after all read unlocks")
	}
	if !panics(l.RUnlock) {
		t.Fatal("expected panic on RUnlock of unlocked RW")
	}
	l.Lock()
	holds(t, section)
	if l.TryRLock() {
		t.Fatal("TryRLock() succeeded while write-locked")
	}
	l.Unlock()
	if !panics(l.Unlock) {
		t.Fatal("expected panic on Unlock of unlocked RW")
	}
	holds(t)
}

// TestModesAndLocksHaveNames verifies Mode, Lock, and RW String() formatting.
func TestModesAndLocksHaveNames(t *testing.T) {
	for m, want := range map[Mode]string{Warn: "warn", Raise: "raise", Off: "off", Mode(7): "mode 7"} {
		if got := m.String(); got != want {
			t.Errorf("Mode(%d).String() = %q, want %q", int(m), got, want)
		}
	}
	l, rw := New("stream"), NewRW("routes")
	if got := l.String(); got != `memlock "stream" unlocked` {
		t.Errorf("unlocked Lock.String() = %q", got)
	}
	l.Lock()
	if got := l.String(); got != `memlock "stream" locked` {
		t.Errorf("locked Lock.String() = %q", got)
	}
	l.Unlock()
	rw.RLock()
	rw.RLock()
	if got := rw.String(); got != `memlock "routes" read-locked 2 times` {
		t.Errorf("read-locked RW.String() = %q", got)
	}
	rw.RUnlock()
	rw.RUnlock()
	rw.Lock()
	if got := rw.String(); got != `memlock "routes" locked` {
		t.Errorf("write-locked RW.String() = %q", got)
	}
	rw.Unlock()
	if got := rw.String(); got != `memlock "routes" unlocked` {
		t.Errorf("unlocked RW.String() = %q", got)
	}
}

// TestUnlockIfHeldReleasesOnlyTheCallersOwnHold verifies that a lock gives up every hold of the calling goroutine and none of another's.
func TestUnlockIfHeldReleasesOnlyTheCallersOwnHold(t *testing.T) {
	moded(t, Raise)
	free := New("route")
	if n := free.UnlockIfHeld(); n != 0 || free.Locked() {
		t.Fatalf("UnlockIfHeld on a free lock released %d hold(s), locked=%v", n, free.Locked())
	}
	nested := Reentrant("run")
	nested.Lock()
	nested.Lock()
	if n := nested.UnlockIfHeld(); n != 2 || nested.Locked() {
		t.Fatalf("UnlockIfHeld released %d of 2 holds, locked=%v", n, nested.Locked())
	}
	holds(t)
	// The lock is free again for anybody.
	if !nested.TryLock() {
		t.Fatal("the lock could not be taken after UnlockIfHeld")
	}
	nested.Unlock()

	// A lock another goroutine holds, under the same name as one of this goroutine's, stays with that goroutine.
	other := New("route")
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		other.Lock()
		close(locked)
		<-release
		other.Unlock()
	}()
	<-locked
	if n := other.UnlockIfHeld(); n != 0 || !other.Locked() {
		t.Fatalf("UnlockIfHeld released %d hold(s) of another goroutine, locked=%v", n, other.Locked())
	}
	close(release)
	<-done
	if other.Locked() {
		t.Fatal("the other goroutine's own unlock did not free the lock")
	}
}

// TestSelfDeadlockPanics verifies self-deadlock panics for Lock, LockContext, RW.Lock, and RW.RLock.
func TestSelfDeadlockPanics(t *testing.T) {
	panicked := func(fn func()) bool {
		done := make(chan bool, 1)
		go func() {
			done <- panics(fn)
		}()
		return <-done
	}
	l := New("stream")
	if !panicked(func() {
		l.Lock()
		defer l.Unlock()
		l.Lock()
	}) {
		t.Error("expected panic on Lock self-deadlock")
	}
	if !panicked(func() {
		l.Lock()
		defer l.Unlock()
		_ = l.LockContext(context.Background())
	}) {
		t.Error("expected panic on LockContext(context.Background()) self-deadlock")
	}
	rw := NewRW("routes")
	if !panicked(func() {
		rw.Lock()
		defer rw.Unlock()
		rw.Lock()
	}) {
		t.Error("expected panic on RW.Lock write self-deadlock")
	}
	if !panicked(func() {
		rw.RLock()
		defer rw.RUnlock()
		rw.Lock()
	}) {
		t.Error("expected panic on RW.Lock while owning RW.RLock")
	}
	if !panicked(func() {
		rw.Lock()
		defer rw.Unlock()
		rw.RLock()
	}) {
		t.Error("expected panic on RW.RLock while owning RW.Lock")
	}
	if !panicked(func() {
		rw.Lock()
		defer rw.Unlock()
		rw.RLocker().Lock()
	}) {
		t.Error("expected panic on RW.RLocker().Lock while owning RW.Lock")
	}
	if l.Locked() || rw.Locked() {
		t.Fatal("locks remained locked after recovered self-deadlock")
	}
}

// TestSplitGenericAndNamed verifies split ignores slashes inside generic type brackets and Named updates zero-value locks.
func TestSplitGenericAndNamed(t *testing.T) {
	for _, tc := range []struct {
		full, pkg, fn string
	}{
		{
			full: "github.com/nickheyer/icebath/v2/pkg/registry.(*List[github.com/nickheyer/icebath/v2/pkg/memlock.Lock]).All",
			pkg:  "github.com/nickheyer/icebath/v2/pkg/registry",
			fn:   "(*List[github.com/nickheyer/icebath/v2/pkg/memlock.Lock]).All",
		},
		{
			full: "example.com/a/b.Fn[map[example.com/x/y.K]example.com/z/w.V]",
			pkg:  "example.com/a/b",
			fn:   "Fn[map[example.com/x/y.K]example.com/z/w.V]",
		},
	} {
		pkg, fn := split(tc.full)
		if pkg != tc.pkg || fn != tc.fn {
			t.Errorf("split(%q) = (%q, %q), want (%q, %q)", tc.full, pkg, fn, tc.pkg, tc.fn)
		}
	}
	var zero Lock
	zero.Named("zero")
	if got := zero.String(); got != `memlock "zero" unlocked` {
		t.Errorf("zero.String() = %q", got)
	}
	var zeroRW RW
	zeroRW.Named("zerorw")
	if got := zeroRW.String(); got != `memlock "zerorw" unlocked` {
		t.Errorf("zeroRW.String() = %q", got)
	}
}
