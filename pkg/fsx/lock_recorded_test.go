package fsx

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// endedPID runs a short system command to its end and returns its pid, which then belongs to no live process
func endedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 0")
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 0")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("running a short command for an ended pid failed: %v", err)
	}
	return cmd.Process.Pid
}

// deadRecord returns a record for a holder that has ended: a finished command's pid, the stamp given, and a start time below every real
// one, so a later process with the same pid never matches it
func deadRecord(pid int, stamp string) Record {
	never := int64(-1)
	return Record{At: 1, PID: pid, Namespace: stamp, Ticks: &never}
}

// encoded returns the JSON text that a holder writes for the record
func encoded(t *testing.T, r Record) string {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("encoding the record %+v failed: %v", r, err)
	}
	return string(data)
}

// holding takes the lock at path through its own handle, the way another process holds it, and writes text after the pad byte the way a
// recorded holder does. Empty text writes nothing. The handle stays open until the test ends
func holding(t *testing.T, path, text string) *os.File {
	t.Helper()
	f, err := openRecord(path)
	if err != nil {
		t.Fatalf("opening %s for the other holder failed: %v", path, err)
	}
	t.Cleanup(func() { f.Close() })
	if ok, err := tryLock(f); err != nil || !ok {
		t.Fatalf("the other holder could not take the free lock on %s: took %v, error %v", path, ok, err)
	}
	if text != "" {
		if _, err := f.WriteAt([]byte(" "+text+"\n"), 0); err != nil {
			t.Fatalf("writing the record for the other holder failed: %v", err)
		}
	}
	return f
}

// readBack reads the holder record at path through a new handle, past the first byte, which a Windows holder locks
func readBack(t *testing.T, path string) (*Record, string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s to read the record failed: %v", path, err)
	}
	defer f.Close()
	return recorded(f)
}

// TestLockRecordedWritesItsRecordAndClearsItOnRelease pins that a held lock records this process, and that a normal release leaves the
// file empty, so a record left in a file always comes from a holder that ended without a release
func TestLockRecordedWritesItsRecordAndClearsItOnRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db.fts_rebuild.lock")
	before := float64(time.Now().Add(-time.Second).UnixNano()) / 1e9
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held || release == nil || holder != nil {
		t.Fatalf("LockRecorded on a free lock gave locked %v, holder %v, error %v; want the lock", held, holder, err)
	}
	after := float64(time.Now().Add(time.Second).UnixNano()) / 1e9
	r, raw := readBack(t, path)
	if r == nil {
		t.Fatalf("the held lock file has %q; want a record for this process", raw)
	}
	stamp, _ := namespace()
	if r.PID != os.Getpid() || r.Namespace != stamp || r.At < before || r.At > after {
		t.Fatalf("the record gives pid %d, namespace %q, moment %f; want pid %d, namespace %q and a moment between %f and %f", r.PID,
			r.Namespace, r.At, os.Getpid(), stamp, before, after)
	}
	_, start, known := lifeOf(os.Getpid())
	switch {
	case known && r.Ticks == nil:
		t.Fatalf("the record has no start ticks; want %d, which the system reports for this process", start)
	case known && *r.Ticks != start:
		t.Fatalf("the record has start ticks %d; want %d", *r.Ticks, start)
	case !known && r.Ticks != nil:
		t.Fatalf("the record has start ticks %d; want nil, because the system does not report them", *r.Ticks)
	}
	release()
	release()
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 0 {
		t.Fatalf("the lock file has %q after the release (error %v); want it empty", data, err)
	}
	again, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("the released lock could not be taken again: locked %v, error %v", held, err)
	}
	again()
}

// TestLockRecordedLeavesALiveHolderItsLock pins that a second taker gets neither the lock nor an error but the live holder's record
// while the first one holds the lock, gets a nil record from a holder that wrote nothing, and gets the lock when the holder releases it
// within the wait
func TestLockRecordedLeavesALiveHolderItsLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.lock")
	first, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded on a free lock gave locked %v, error %v; want the lock", held, err)
	}
	t.Cleanup(first)
	written, _ := readBack(t, path)
	if written == nil {
		t.Fatalf("the first holder did not write a record")
	}
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || held || release != nil {
		t.Fatalf("a second LockRecorded while the first holds the lock gave locked %v, error %v; want it unlocked with a nil error", held,
			err)
	}
	if holder == nil || holder.PID != written.PID || holder.At != written.At {
		t.Fatalf("the second taker got the holder %v; want the record that the first holder wrote, %v", holder, written)
	}
	if kept, _ := readBack(t, path); kept == nil || kept.At != written.At {
		t.Fatalf("the lock file has %v after the second attempt; want the first holder's record %v unchanged", kept, written)
	}

	bare := filepath.Join(t.TempDir(), "bare.lock")
	holding(t, bare, "")
	release, held, holder, err = LockRecorded(context.Background(), bare, 0)
	if err != nil || held || release != nil || holder != nil {
		t.Fatalf("LockRecorded on a lock without a record gave locked %v, holder %v, error %v; want it unlocked with a nil holder and a "+
			"nil error", held, holder, err)
	}

	go func() {
		time.Sleep(lockPoll)
		first()
	}()
	waited, held, _, err := LockRecorded(context.Background(), path, time.Minute)
	if err != nil || !held {
		t.Fatalf("LockRecorded did not take the lock that its holder released within the wait: locked %v, error %v", held, err)
	}
	waited()
}

// TestLockRecordedBreaksTheLockOfADeadHolder pins the orphan break: a lock that stays held while its record gives an ended pid is
// broken after the second read, the path then points to a fresh file, and the fresh file keeps this process's record
func TestLockRecordedBreaksTheLockOfADeadHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orphan.lock")
	stamp, _ := namespace()
	orphan := holding(t, path, encoded(t, deadRecord(endedPID(t), stamp)))
	release, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded over a dead holder's lock gave locked %v, error %v; want the lock broken and taken", held, err)
	}
	defer release()
	if sameFile(orphan, path) {
		t.Fatalf("the path still points to the orphaned file; want a fresh file")
	}
	if r, raw := readBack(t, path); r == nil || r.PID != os.Getpid() {
		t.Fatalf("the fresh lock file has %q; want this process's record", raw)
	}
}

// TestSuspicionBreaksOnlyOnTheSecondReadOfOneDeadRecord pins the two-read rule: a dead record read once is never due for a break, a
// different record in between starts the count again, a live record clears the suspicion, and one wait breaks once at most
func TestSuspicionBreaksOnlyOnTheSecondReadOfOneDeadRecord(t *testing.T) {
	dead := deadRecord(endedPID(t), "")
	live := Record{PID: os.Getpid()}
	var s suspicion
	if s.weigh(&dead, "first") {
		t.Fatalf("a dead record read once is due for a break; want a second read first")
	}
	if !s.weigh(&dead, "first") {
		t.Fatalf("the same dead record read twice is not due for a break")
	}
	if s.weigh(&dead, "first") {
		t.Fatalf("a break is due again on the read right after one; want two new reads")
	}

	s = suspicion{}
	s.weigh(&dead, "first")
	if s.weigh(&dead, "second") {
		t.Fatalf("a different dead record read once is due for a break; want the same record read again first")
	}
	if !s.weigh(&dead, "second") {
		t.Fatalf("the second dead record read twice is not due for a break")
	}

	s = suspicion{}
	s.weigh(&dead, "first")
	if s.weigh(&live, "live") || s.raw != "" {
		t.Fatalf("a live record left the suspicion %q; want it cleared and no break", s.raw)
	}
	if s.weigh(&dead, "first") {
		t.Fatalf("a dead record read once after a live one is due for a break")
	}
	if s.weigh(nil, "") || s.raw != "" {
		t.Fatalf("a missing record left the suspicion %q; want it cleared and no break", s.raw)
	}

	s = suspicion{broke: true}
	s.weigh(&dead, "first")
	if s.weigh(&dead, "first") {
		t.Fatalf("a wait that broke a lock already is due for a second break")
	}
}

// TestBreakLockKeepsAFileThatChanged pins that a break reads the file again under the break lock: a record that changed since the
// attempt, or a handle on another file, keeps the file in place, and only the matching record frees the path
func TestBreakLockKeepsAFileThatChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "changed.lock")
	stamp, _ := namespace()
	dead := encoded(t, deadRecord(endedPID(t), stamp))
	orphan := holding(t, path, dead)
	f, err := openRecord(path)
	if err != nil {
		t.Fatalf("opening %s for the breaker failed: %v", path, err)
	}
	t.Cleanup(func() { f.Close() })
	if freed, err := breakLock(f, path, dead+" "); err != nil || freed {
		t.Fatalf("breakLock with a record that changed gave freed %v, error %v; want the file kept", freed, err)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("the file moved away although its record changed")
	}
	other, err := openRecord(filepath.Join(dir, "other.lock"))
	if err != nil {
		t.Fatalf("opening another lock file failed: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if freed, err := breakLock(other, path, dead); err != nil || freed {
		t.Fatalf("breakLock through a handle on another file gave freed %v, error %v; want the file kept", freed, err)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("the file moved away through a handle on another file")
	}
	if freed, err := breakLock(f, path, dead); err != nil || !freed {
		t.Fatalf("breakLock with the same dead record gave freed %v, error %v; want the path freed", freed, err)
	}
	if sameFile(orphan, path) {
		t.Fatalf("the path still points to the broken file after the break")
	}
}

// TestDeadProbesNoPidFromAnotherNamespace pins the namespace rule: a record stamped with another namespace is never probed and its lock
// is never broken, while an unstamped record and a record with this namespace are probed
func TestDeadProbesNoPidFromAnotherNamespace(t *testing.T) {
	pid := endedPID(t)
	stamp, _ := namespace()
	foreign := deadRecord(pid, "another:"+stamp)
	if checkable(foreign.Namespace) || Dead(&foreign) {
		t.Fatalf("a record stamped %q was probed here, where the namespace is %q; want it skipped", foreign.Namespace, stamp)
	}
	unstamped := deadRecord(pid, "")
	if !checkable("") || !Dead(&unstamped) {
		t.Fatalf("an unstamped record with an ended pid did not count as dead; want it probed")
	}
	local := deadRecord(pid, stamp)
	if !Dead(&local) {
		t.Fatalf("a record with this namespace %q and an ended pid did not count as dead", stamp)
	}

	path := filepath.Join(t.TempDir(), "foreign.lock")
	orphan := holding(t, path, encoded(t, foreign))
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || held || release != nil {
		t.Fatalf("LockRecorded over a foreign holder's lock gave locked %v, error %v; want it unlocked with a nil error", held, err)
	}
	if holder == nil || holder.Namespace != foreign.Namespace {
		t.Fatalf("LockRecorded reported the holder %v; want the foreign record %v", holder, foreign)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("a foreign holder's lock file moved away; want it never broken")
	}
}

// TestLockRecordedEndsWithTheContext pins that a negative timeout waits on a live holder until the context ends, and then returns the
// context's error with no lock
func TestLockRecordedEndsWithTheContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.lock")
	first, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded on a free lock gave locked %v, error %v; want the lock", held, err)
	}
	defer first()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, held, holder, err := LockRecorded(ctx, path, -1)
	if !errors.Is(err, context.Canceled) || held || release != nil {
		t.Fatalf("LockRecorded with an ended context gave locked %v, error %v; want it unlocked with context.Canceled", held, err)
	}
	if holder == nil || holder.PID != os.Getpid() {
		t.Fatalf("LockRecorded reported the holder %v; want this process's record", holder)
	}
}

// TestLockRecordedFailsOnAnUnopenablePath pins the rule that a lock file that cannot be opened gives an error and never a held lock
func TestLockRecordedFailsOnAnUnopenablePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "folder.lock")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("making a folder at %s failed: %v", path, err)
	}
	release, held, _, err := LockRecorded(context.Background(), path, 0)
	if err == nil || held || release != nil {
		t.Fatalf("LockRecorded on a folder gave locked %v, error %v; want an error without the lock", held, err)
	}
}

// TestRecordString pins the holder description for a missing record, a record with an age, and records without a usable moment
func TestRecordString(t *testing.T) {
	var missing *Record
	if got := missing.String(); got != "an unknown process that recorded nothing" {
		t.Fatalf("a missing record reads %q", got)
	}
	aged := &Record{PID: 123, At: float64(time.Now().Add(-40*time.Minute-30*time.Second).UnixNano()) / 1e9}
	if got := aged.String(); got != "process 123, which took the lock 40 minutes ago" {
		t.Fatalf("a record from 40 minutes ago reads %q", got)
	}
	for _, at := range []float64{0, -5, float64(time.Now().Add(time.Hour).UnixNano()) / 1e9, math.MaxFloat64} {
		if got := (&Record{PID: 123, At: at}).String(); got != "process 123" {
			t.Fatalf("a record with the moment %g reads %q; want only the process", at, got)
		}
	}
}

// TestDeadSettlesOnlyWhatTheSystemProves pins Dead for this process, an ended process, a recycled pid and records the system cannot
// settle
func TestDeadSettlesOnlyWhatTheSystemProves(t *testing.T) {
	stamp, _ := namespace()
	self := Record{PID: os.Getpid(), Namespace: stamp}
	_, start, known := lifeOf(os.Getpid())
	if known {
		self.Ticks = &start
	}
	if Dead(&self) {
		t.Fatalf("Dead says this running process ended")
	}
	ended := deadRecord(endedPID(t), stamp)
	if !Dead(&ended) {
		t.Fatalf("Dead says the finished command with pid %d still runs", ended.PID)
	}
	recycled := deadRecord(os.Getpid(), stamp)
	if Dead(&recycled) != known {
		t.Fatalf("Dead gives %v for a record with this pid and another start time; want %v, which says whether the system reports start "+
			"times", Dead(&recycled), known)
	}
	beyond := math.MaxInt32
	beyond++
	for _, r := range []*Record{nil, {PID: 0}, {PID: -4}, {PID: beyond}, {PID: os.Getpid(), Namespace: stamp}} {
		if Dead(r) {
			t.Fatalf("Dead says the holder in %v ended; want false, because the system cannot prove it", r)
		}
	}
}

// TestTimeoutErrorSentence pins the sentence a timed out Lock reports, and that the error matches os.ErrDeadlineExceeded
func TestTimeoutErrorSentence(t *testing.T) {
	once := &TimeoutError{Path: "p.lock"}
	if got := once.Error(); got != "The lock file p.lock is locked by another process. Try again once that process finishes." {
		t.Fatalf("a timeout with no wait reads %q", got)
	}
	waited := &TimeoutError{Path: "p.lock", Timeout: 2 * time.Second, Holder: 7}
	if got := waited.Error(); got != "The lock file p.lock stayed locked by another process for 2 seconds, probably process 7. Try again once "+
		"that process finishes." {
		t.Fatalf("a timeout after a wait reads %q", got)
	}
	if !errors.Is(waited, os.ErrDeadlineExceeded) {
		t.Fatalf("the timeout does not match os.ErrDeadlineExceeded")
	}
}
