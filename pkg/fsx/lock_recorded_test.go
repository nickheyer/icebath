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

// endedPID runs a short-lived subprocess and returns its exited PID.
func endedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 0")
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 0")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("running subprocess for exited PID failed: %v", err)
	}
	return cmd.Process.Pid
}

// deadRecord builds a Record for an exited process with impossible start ticks so PID reuse cannot match it.
func deadRecord(pid int, stamp string) Record {
	never := int64(-1)
	return Record{At: 1, PID: pid, Namespace: stamp, Ticks: &never}
}

// encoded marshals r to JSON for test lock files.
func encoded(t *testing.T, r Record) string {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshaling record %+v failed: %v", r, err)
	}
	return string(data)
}

// holding acquires the lock at path on an independent descriptor and optionally writes text past byte 0.
func holding(t *testing.T, path, text string) *os.File {
	t.Helper()
	f, err := openRecord(path)
	if err != nil {
		t.Fatalf("opening %s for holder failed: %v", path, err)
	}
	t.Cleanup(func() { f.Close() })
	if ok, err := tryLock(f); err != nil || !ok {
		t.Fatalf("tryLock(%s) = %v, %v; want true, nil", path, ok, err)
	}
	if text != "" {
		if _, err := f.WriteAt([]byte(" "+text+"\n"), 0); err != nil {
			t.Fatalf("writing holder record failed: %v", err)
		}
	}
	return f
}

// readBack reads and parses the holder Record from path via a fresh descriptor.
func readBack(t *testing.T, path string) (*Record, string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s to read record failed: %v", path, err)
	}
	defer f.Close()
	return recorded(f)
}

// TestLockRecordedWritesItsRecordAndClearsItOnRelease verifies LockRecorded writes the holder record and truncates it on release.
func TestLockRecordedWritesItsRecordAndClearsItOnRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db.fts_rebuild.lock")
	before := float64(time.Now().Add(-time.Second).UnixNano()) / 1e9
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held || release == nil || holder != nil {
		t.Fatalf("LockRecorded() on free lock = held:%v holder:%v err:%v, want held:true", held, holder, err)
	}
	after := float64(time.Now().Add(time.Second).UnixNano()) / 1e9
	r, raw := readBack(t, path)
	if r == nil {
		t.Fatalf("lock file content = %q, want valid record", raw)
	}
	stamp, _ := namespace()
	if r.PID != os.Getpid() || r.Namespace != stamp || r.At < before || r.At > after {
		t.Fatalf("record = (pid:%d ns:%q at:%f), want (pid:%d ns:%q at:[%f,%f])", r.PID,
			r.Namespace, r.At, os.Getpid(), stamp, before, after)
	}
	_, start, known := lifeOf(os.Getpid())
	switch {
	case known && r.Ticks == nil:
		t.Fatalf("record Ticks = nil, want %d", start)
	case known && *r.Ticks != start:
		t.Fatalf("record Ticks = %d, want %d", *r.Ticks, start)
	case !known && r.Ticks != nil:
		t.Fatalf("record Ticks = %d, want nil", *r.Ticks)
	}
	release()
	release()
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 0 {
		t.Fatalf("lock file after release = %q (%v), want empty", data, err)
	}
	again, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded() after release = held:%v err:%v, want held:true", held, err)
	}
	again()
}

// TestLockRecordedLeavesALiveHolderItsLock verifies LockRecorded returns active holder metadata on contention and acquires after release.
func TestLockRecordedLeavesALiveHolderItsLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.lock")
	first, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("first LockRecorded() = held:%v err:%v, want held:true", held, err)
	}
	t.Cleanup(first)
	written, _ := readBack(t, path)
	if written == nil {
		t.Fatalf("first holder did not write a record")
	}
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || held || release != nil {
		t.Fatalf("contended LockRecorded() = held:%v err:%v, want held:false err:nil", held, err)
	}
	if holder == nil || holder.PID != written.PID || holder.At != written.At {
		t.Fatalf("contended holder = %v, want %v", holder, written)
	}
	if kept, _ := readBack(t, path); kept == nil || kept.At != written.At {
		t.Fatalf("lock file record = %v, want unchanged %v", kept, written)
	}

	bare := filepath.Join(t.TempDir(), "bare.lock")
	holding(t, bare, "")
	release, held, holder, err = LockRecorded(context.Background(), bare, 0)
	if err != nil || held || release != nil || holder != nil {
		t.Fatalf("LockRecorded() on unrecorded lock = held:%v holder:%v err:%v, want false/nil/nil", held, holder, err)
	}

	go func() {
		time.Sleep(lockPoll)
		first()
	}()
	waited, held, _, err := LockRecorded(context.Background(), path, time.Minute)
	if err != nil || !held {
		t.Fatalf("LockRecorded() waiting for release = held:%v err:%v, want held:true", held, err)
	}
	waited()
}

// TestLockRecordedBreaksTheLockOfADeadHolder verifies LockRecorded breaks an orphaned lock after two matching dead-holder reads.
func TestLockRecordedBreaksTheLockOfADeadHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orphan.lock")
	stamp, _ := namespace()
	orphan := holding(t, path, encoded(t, deadRecord(endedPID(t), stamp)))
	release, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded() over dead holder = held:%v err:%v, want held:true", held, err)
	}
	defer release()
	if sameFile(orphan, path) {
		t.Fatalf("path still points to orphaned lock file; want replaced file")
	}
	if r, raw := readBack(t, path); r == nil || r.PID != os.Getpid() {
		t.Fatalf("replacement lock file = %q, want current process record", raw)
	}
}

// TestSuspicionBreaksOnlyOnTheSecondReadOfOneDeadRecord verifies the two-read confirmation rule and single-break limit on suspicion.
func TestSuspicionBreaksOnlyOnTheSecondReadOfOneDeadRecord(t *testing.T) {
	dead := deadRecord(endedPID(t), "")
	live := Record{PID: os.Getpid()}
	var s suspicion
	if s.weigh(&dead, "first") {
		t.Fatalf("first dead read triggered break; want false")
	}
	if !s.weigh(&dead, "first") {
		t.Fatalf("second matching dead read did not trigger break")
	}
	if s.weigh(&dead, "first") {
		t.Fatalf("third consecutive read triggered break immediately; want reset")
	}

	s = suspicion{}
	s.weigh(&dead, "first")
	if s.weigh(&dead, "second") {
		t.Fatalf("changed dead record triggered break on first read; want false")
	}
	if !s.weigh(&dead, "second") {
		t.Fatalf("second read of new dead record did not trigger break")
	}

	s = suspicion{}
	s.weigh(&dead, "first")
	if s.weigh(&live, "live") || s.raw != "" {
		t.Fatalf("live record left raw=%q, want cleared and false", s.raw)
	}
	if s.weigh(&dead, "first") {
		t.Fatalf("first dead read after live record triggered break")
	}
	if s.weigh(nil, "") || s.raw != "" {
		t.Fatalf("nil record left raw=%q, want cleared and false", s.raw)
	}

	s = suspicion{broke: true}
	s.weigh(&dead, "first")
	if s.weigh(&dead, "first") {
		t.Fatalf("suspicion allowed a second break in the same wait")
	}
}

// TestBreakLockKeepsAFileThatChanged verifies breakLock aborts if the record changed or the file descriptor no longer matches path.
func TestBreakLockKeepsAFileThatChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "changed.lock")
	stamp, _ := namespace()
	dead := encoded(t, deadRecord(endedPID(t), stamp))
	orphan := holding(t, path, dead)
	f, err := openRecord(path)
	if err != nil {
		t.Fatalf("opening %s failed: %v", path, err)
	}
	t.Cleanup(func() { f.Close() })
	if freed, err := breakLock(f, path, dead+" "); err != nil || freed {
		t.Fatalf("breakLock() with stale raw = %v, %v; want false, nil", freed, err)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("lock file removed despite record mismatch")
	}
	other, err := openRecord(filepath.Join(dir, "other.lock"))
	if err != nil {
		t.Fatalf("opening other lock file failed: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	if freed, err := breakLock(other, path, dead); err != nil || freed {
		t.Fatalf("breakLock() with mismatched handle = %v, %v; want false, nil", freed, err)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("lock file removed through mismatched handle")
	}
	if freed, err := breakLock(f, path, dead); err != nil || !freed {
		t.Fatalf("breakLock() with matching handle and raw = %v, %v; want true, nil", freed, err)
	}
	if sameFile(orphan, path) {
		t.Fatalf("broken lock file still exists at path")
	}
}

// TestDeadProbesNoPidFromAnotherNamespace verifies Dead skips PID checks for records from foreign namespaces.
func TestDeadProbesNoPidFromAnotherNamespace(t *testing.T) {
	pid := endedPID(t)
	stamp, _ := namespace()
	foreign := deadRecord(pid, "another:"+stamp)
	if checkable(foreign.Namespace) || Dead(&foreign) {
		t.Fatalf("foreign namespace %q was probed against local %q; want skipped", foreign.Namespace, stamp)
	}
	unstamped := deadRecord(pid, "")
	if !checkable("") || !Dead(&unstamped) {
		t.Fatalf("unstamped record with exited PID did not report dead")
	}
	local := deadRecord(pid, stamp)
	if !Dead(&local) {
		t.Fatalf("local namespace %q record with exited PID did not report dead", stamp)
	}

	path := filepath.Join(t.TempDir(), "foreign.lock")
	orphan := holding(t, path, encoded(t, foreign))
	release, held, holder, err := LockRecorded(context.Background(), path, 0)
	if err != nil || held || release != nil {
		t.Fatalf("LockRecorded() over foreign lock = held:%v err:%v, want false/nil", held, err)
	}
	if holder == nil || holder.Namespace != foreign.Namespace {
		t.Fatalf("LockRecorded() holder = %v, want %v", holder, foreign)
	}
	if !sameFile(orphan, path) {
		t.Fatalf("foreign lock file was broken; want preserved")
	}
}

// TestLockRecordedEndsWithTheContext verifies negative timeouts wait until context cancellation and return ctx.Err().
func TestLockRecordedEndsWithTheContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.lock")
	first, held, _, err := LockRecorded(context.Background(), path, 0)
	if err != nil || !held {
		t.Fatalf("LockRecorded() on free lock = held:%v err:%v, want held:true", held, err)
	}
	defer first()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, held, holder, err := LockRecorded(ctx, path, -1)
	if !errors.Is(err, context.Canceled) || held || release != nil {
		t.Fatalf("LockRecorded() with canceled context = held:%v err:%v, want false/context.Canceled", held, err)
	}
	if holder == nil || holder.PID != os.Getpid() {
		t.Fatalf("LockRecorded() holder = %v, want current process", holder)
	}
}

// TestLockRecordedFailsOnAnUnopenablePath verifies LockRecorded returns an error when path cannot be opened as a file.
func TestLockRecordedFailsOnAnUnopenablePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "folder.lock")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("os.Mkdir(%s) failed: %v", path, err)
	}
	release, held, _, err := LockRecorded(context.Background(), path, 0)
	if err == nil || held || release != nil {
		t.Fatalf("LockRecorded() on directory = held:%v err:%v, want error", held, err)
	}
}

// TestRecordString verifies Record.String formatting for nil records, valid ages, and out-of-range timestamps.
func TestRecordString(t *testing.T) {
	var missing *Record
	if got := missing.String(); got != "an unknown process without a lock record" {
		t.Fatalf("nil Record.String() = %q", got)
	}
	aged := &Record{PID: 123, At: float64(time.Now().Add(-40*time.Minute-30*time.Second).UnixNano()) / 1e9}
	if got := aged.String(); got != "process 123 (acquired 40 minutes ago)" {
		t.Fatalf("aged Record.String() = %q", got)
	}
	for _, at := range []float64{0, -5, float64(time.Now().Add(time.Hour).UnixNano()) / 1e9, math.MaxFloat64} {
		if got := (&Record{PID: 123, At: at}).String(); got != "process 123" {
			t.Fatalf("Record.String() with At=%g = %q, want %q", at, got, "process 123")
		}
	}
}

// TestDeadSettlesOnlyWhatTheSystemProves verifies Dead for live, exited, recycled-PID, and ambiguous records.
func TestDeadSettlesOnlyWhatTheSystemProves(t *testing.T) {
	stamp, _ := namespace()
	self := Record{PID: os.Getpid(), Namespace: stamp}
	_, start, known := lifeOf(os.Getpid())
	if known {
		self.Ticks = &start
	}
	if Dead(&self) {
		t.Fatalf("Dead() returned true for running process")
	}
	ended := deadRecord(endedPID(t), stamp)
	if !Dead(&ended) {
		t.Fatalf("Dead() returned false for exited PID %d", ended.PID)
	}
	recycled := deadRecord(os.Getpid(), stamp)
	if Dead(&recycled) != known {
		t.Fatalf("Dead() for mismatched start time = %v, want %v (known=%v)", Dead(&recycled), known, known)
	}
	beyond := math.MaxInt32
	beyond++
	for _, r := range []*Record{nil, {PID: 0}, {PID: -4}, {PID: beyond}, {PID: os.Getpid(), Namespace: stamp}} {
		if Dead(r) {
			t.Fatalf("Dead(%v) = true, want false for ambiguous record", r)
		}
	}
}

// TestTimeoutErrorSentence verifies TimeoutError formatting and os.ErrDeadlineExceeded unwrapping.
func TestTimeoutErrorSentence(t *testing.T) {
	once := &TimeoutError{Path: "p.lock"}
	if got := once.Error(); got != "Lock file p.lock is in use by another process. Wait for that process to finish and retry." {
		t.Fatalf("TimeoutError(0).Error() = %q", got)
	}
	waited := &TimeoutError{Path: "p.lock", Timeout: 2 * time.Second, Holder: 7}
	if got := waited.Error(); got != "Lock file p.lock remained locked by another process for 2 seconds (PID 7). Wait for that process to finish and retry." {
		t.Fatalf("TimeoutError(2s).Error() = %q", got)
	}
	if !errors.Is(waited, os.ErrDeadlineExceeded) {
		t.Fatalf("TimeoutError does not unwrap to os.ErrDeadlineExceeded")
	}
}
