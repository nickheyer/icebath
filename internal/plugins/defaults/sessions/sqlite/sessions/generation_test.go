package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// otherFile is an identity no file of a test has, which stands in for a log file that another file replaced at the path
var otherFile = sqlitex.Identity{Dev: 1, Ino: 1}

// walOf returns a copy of what the store knows about the log generation of the file it has open
func walOf(st *store) walGeneration {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := st.wal
	out.sidecars = maps.Clone(st.wal.sidecars)
	return out
}

// loseLog makes the store take the log files with the suffixes for replaced at the path, as it does when another process removed them
// and started a newer generation there
func loseLog(st *store, suffixes ...string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, suffix := range suffixes {
		st.wal.sidecars[suffix] = otherFile
	}
}

// writerKept reports whether the writer connection the store had open is among those kept open for the life of the process
func writerKept(st *store) bool {
	st.mu.Lock()
	db := st.db
	st.mu.Unlock()
	keptWriters.Lock()
	defer keptWriters.Unlock()
	return db != nil && slices.Contains(keptWriters.dbs, db)
}

// manifestTrigger returns the moment the manifest of a capture folder names, halt or close
func manifestTrigger(t *testing.T, folder string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(folder, sqlitex.RetiredManifest))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Trigger string `json:"trigger"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest.Trigger
}

// forgetLoss drops what the store knows about the log generation of its handle and lets the handle close cleanly, for a system where no
// capture can find the log among the descriptors of the process
func forgetLoss(t *testing.T, st *store) {
	t.Helper()
	st.mu.Lock()
	st.wal = walGeneration{}
	st.halted = nil
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// The open records the identity of each log file it finds beside the file, a clean close forgets them because the close ends that
// generation, and the next open records the generation it finds and writes on (upstream test_clean_open_and_second_open_still_work)
func TestOpenRecordsTheLogFilesItWritesInto(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-first', '1')`)
	first := walOf(st)
	if want := sqlitex.SidecarIdentities(fsx.Resolved(st.path)); len(want) == 0 || !maps.Equal(first.sidecars, want) {
		t.Fatalf("the open recorded the log files %v, and the files beside the database are %v", first.sidecars, want)
	}
	if first.lost || first.captured != "" || first.kept {
		t.Fatalf("a fresh open starts its generation as %+v", first)
	}
	st.mu.Lock()
	lost := st.walLost()
	st.mu.Unlock()
	if lost {
		t.Fatal("the generation the open recorded counts as lost while its files are in place")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if closed := walOf(st); len(closed.sidecars) != 0 || closed.base != "" {
		t.Fatalf("the clean close kept the generation %+v", closed)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-second', '1')`)
	if again := walOf(st); !maps.Equal(again.sidecars, sqlitex.SidecarIdentities(fsx.Resolved(st.path))) || len(again.sidecars) == 0 {
		t.Fatalf("the second open recorded %v", again.sidecars)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('k14-first', 'k14-second')`); n != 2 {
		t.Fatalf("the second open reads %d of the two rows", n)
	}
}

// A file that keeps a rollback journal has no log generation to lose, so its open records none and nothing counts as lost (upstream
// test_delete_journal_two_writers_still_work)
func TestARollbackJournalHasNoLogToLose(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	if recorded := walOf(st); len(recorded.sidecars) != 0 {
		t.Fatalf("the open of a rollback journal recorded the log files %v", recorded.sidecars)
	}
	st.mu.Lock()
	lost := st.walLost()
	st.mu.Unlock()
	if lost {
		t.Fatal("a file with a rollback journal counts its log as lost")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-rollback', '1')`)
}

// A write through a handle whose log generation is gone from the path is refused as a lost log, which the agent treats as a halt, and so
// is every later write. The lost log is kept in a capture folder beside the database once, at the halt, and the close then keeps the
// writer connection open for the life of the process without a second capture (upstream test_writer_halts_after_own_wal_unlinked and
// test_halt_captures_the_exact_retired_generation). A system where the process can't list its descriptors keeps no capture, and its
// close refuses
func TestALostLogStopsWritesAndKeepsTheWriterOpen(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	loseLog(st, "-shm")
	for range 2 {
		err := st.write(t.Context(), func(*sql.Tx) error { return nil })
		if !errors.Is(err, fault.ErrDeletedWAL) || !errors.Is(err, sessions.ErrHalted) || classify(err) != fault.CauseDeletedWAL {
			t.Fatalf("a write through a handle that lost its log answered %v", err)
		}
	}
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		if got := walOf(st); !got.lost || got.captured != "" {
			t.Fatalf("without descriptors to search the handle keeps %+v", got)
		}
		if err := st.Close(); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("the close of an uncaptured lost log answered %v", err)
		}
		forgetLoss(t, st)
		return
	}
	halted := walOf(st)
	if !halted.lost || halted.captured == "" || filepath.Dir(halted.captured) != filepath.Dir(st.path) {
		t.Fatalf("the halt left the generation %+v beside %s", halted, st.path)
	}
	if trigger := manifestTrigger(t, halted.captured); trigger != "halt" {
		t.Fatalf("the capture at the halt names the trigger %q", trigger)
	}
	st.mu.Lock()
	writer := st.db
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatalf("the close of a captured lost log failed: %v", err)
	}
	keptWriters.Lock()
	kept := slices.Contains(keptWriters.dbs, writer)
	keptWriters.Unlock()
	closed := walOf(st)
	if !kept || !closed.kept || closed.captured != halted.captured {
		t.Fatalf("the close kept the writer %t and left the generation %+v, want the writer kept and the capture %s alone", kept, closed,
			halted.captured)
	}
	if err := writer.Ping(); err != nil {
		t.Fatalf("the writer connection of the lost log was closed: %v", err)
	}
}

// A loss that no write saw is found by the close, which keeps the lost log with the close as its trigger before it lets the handle go
// (upstream test_close_captures_when_the_loss_is_first_seen_at_close)
func TestCloseKeepsALogItFirstFindsLost(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	loseLog(st, "-shm")
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		if err := st.Close(); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("the close of an uncaptured lost log answered %v", err)
		}
		forgetLoss(t, st)
		return
	}
	if err := st.Close(); err != nil {
		t.Fatalf("the close that found the loss failed: %v", err)
	}
	got := walOf(st)
	if !got.lost || !got.kept || got.captured == "" {
		t.Fatalf("the close left the generation %+v", got)
	}
	if trigger := manifestTrigger(t, got.captured); trigger != "close" {
		t.Fatalf("the capture at the close names the trigger %q", trigger)
	}
}

// A close that can't keep the lost log refuses to settle: the error is a lost log with the capture failure in its chain, the handle stays
// open with its readers and writes stay refused, and the writer connection is already kept open, so an exit before the next close can't
// checkpoint the lost frames. The next close, once the log can be found, keeps it and lets the handle go (upstream
// test_close_refuses_to_settle_without_a_capture and test_capture_refuses_to_guess_by_pathname)
func TestCloseRefusesToSettleALostLogWithoutACopy(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	held := walOf(st).sidecars["-wal"]
	loseLog(st, "-wal", "-shm")
	err := st.Close()
	if _, uncaptured := errors.AsType[*sqlitex.CaptureError](err); !uncaptured || !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("the close of a log no descriptor holds answered %v", err)
	}
	st.mu.Lock()
	open := st.db != nil && st.reader != nil
	st.mu.Unlock()
	if !open || !writerKept(st) || walOf(st).captured != "" {
		t.Fatalf("the refused close left the handle open %t, kept %t, captured %q", open, writerKept(st), walOf(st).captured)
	}
	if err := st.write(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("a write after the refused close answered %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-seed'`); n != 1 {
		t.Fatalf("a read after the refused close counted %d rows", n)
	}
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		forgetLoss(t, st)
		return
	}
	st.mu.Lock()
	st.wal.sidecars["-wal"] = held
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatalf("the close once the log can be found failed: %v", err)
	}
	got := walOf(st)
	if got.captured == "" || !got.kept || manifestTrigger(t, got.captured) != "close" {
		t.Fatalf("the second close left the generation %+v", got)
	}
	st.mu.Lock()
	closed := st.db == nil && st.reader == nil
	st.mu.Unlock()
	if !closed {
		t.Fatal("the second close kept the handle")
	}
}
