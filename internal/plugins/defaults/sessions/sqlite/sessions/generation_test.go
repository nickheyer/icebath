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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// otherFile is a synthetic file identity representing a replaced sidecar file.
var otherFile = sqlitex.Identity{Dev: 1, Ino: 1}

// walOf returns a snapshot of st's tracked WAL generation state.
func walOf(st *store) walGeneration {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := st.wal
	out.sidecars = maps.Clone(st.wal.sidecars)
	return out
}

// loseLog overrides the tracked sidecar identities so the store treats them as replaced.
func loseLog(st *store, suffixes ...string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, suffix := range suffixes {
		st.wal.sidecars[suffix] = otherFile
	}
}

// writerKept reports whether st's writer connection is currently retained in keptWriters.
func writerKept(st *store) bool {
	st.mu.Lock()
	db := st.db
	st.mu.Unlock()
	keptWriters.Lock()
	defer keptWriters.Unlock()
	return db != nil && slices.Contains(keptWriters.dbs, db)
}

// manifestTrigger reads the trigger field ("halt" or "close") from a capture directory manifest.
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

// forgetLoss clears tracked WAL generation state and closes st cleanly when descriptor capture is unavailable.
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

// Verifies that open records WAL sidecar identities, clean close clears them, and reopening tracks the new generation.
func TestOpenRecordsTheLogFilesItWritesInto(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-first', '1')`)
	first := walOf(st)
	if want := sqlitex.SidecarIdentities(fsx.Resolved(st.path)); len(want) == 0 || !maps.Equal(first.sidecars, want) {
		t.Fatalf("recorded sidecars = %v, actual sidecars = %v", first.sidecars, want)
	}
	if first.lost || first.captured != "" || first.kept {
		t.Fatalf("unexpected initial WAL generation state: %+v", first)
	}
	st.mu.Lock()
	lost := st.walLost()
	st.mu.Unlock()
	if lost {
		t.Fatal("intact WAL sidecars reported as lost")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if closed := walOf(st); len(closed.sidecars) != 0 || closed.base != "" {
		t.Fatalf("clean close did not clear WAL state: %+v", closed)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-second', '1')`)
	if again := walOf(st); !maps.Equal(again.sidecars, sqlitex.SidecarIdentities(fsx.Resolved(st.path))) || len(again.sidecars) == 0 {
		t.Fatalf("second open recorded sidecars %v", again.sidecars)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('k14-first', 'k14-second')`); n != 2 {
		t.Fatalf("second open read %d rows, want 2", n)
	}
}

// Verifies that rollback-journal databases track no WAL sidecars and never report WAL loss.
func TestARollbackJournalHasNoLogToLose(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	if recorded := walOf(st); len(recorded.sidecars) != 0 {
		t.Fatalf("rollback journal recorded sidecars %v", recorded.sidecars)
	}
	st.mu.Lock()
	lost := st.walLost()
	st.mu.Unlock()
	if lost {
		t.Fatal("rollback journal reported WAL as lost")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-rollback', '1')`)
}

// Verifies that a lost WAL generation halts writes, captures the retired WAL once, and retains the writer connection on close.
func TestALostLogStopsWritesAndKeepsTheWriterOpen(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	loseLog(st, "-shm")
	for range 2 {
		err := st.write(t.Context(), func(*sql.Tx) error { return nil })
		if !errors.Is(err, fault.ErrDeletedWAL) || !errors.Is(err, sessions.ErrHalted) || classify(err) != fault.CauseDeletedWAL {
			t.Fatalf("write after lost WAL returned %v", err)
		}
	}
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		if got := walOf(st); !got.lost || got.captured != "" {
			t.Fatalf("without descriptors, WAL state = %+v", got)
		}
		if err := st.Close(); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("close of uncaptured lost WAL returned %v", err)
		}
		forgetLoss(t, st)
		return
	}
	halted := walOf(st)
	if !halted.lost || halted.captured == "" || filepath.Dir(halted.captured) != filepath.Dir(st.path) {
		t.Fatalf("halt produced WAL state %+v next to %s", halted, st.path)
	}
	if trigger := manifestTrigger(t, halted.captured); trigger != "halt" {
		t.Fatalf("halt capture manifest trigger = %q, want halt", trigger)
	}
	st.mu.Lock()
	writer := st.db
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatalf("close of captured lost WAL failed: %v", err)
	}
	keptWriters.Lock()
	kept := slices.Contains(keptWriters.dbs, writer)
	keptWriters.Unlock()
	closed := walOf(st)
	if !kept || !closed.kept || closed.captured != halted.captured {
		t.Fatalf("close kept=%t state=%+v, want writer kept with capture %s", kept, closed, halted.captured)
	}
	if err := writer.Ping(); err != nil {
		t.Fatalf("retained writer connection was closed: %v", err)
	}
}

// Verifies that close captures a lost WAL with trigger "close" when no write ran after the loss.
func TestCloseKeepsALogItFirstFindsLost(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	loseLog(st, "-shm")
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		if err := st.Close(); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("close of uncaptured lost WAL returned %v", err)
		}
		forgetLoss(t, st)
		return
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	got := walOf(st)
	if !got.lost || !got.kept || got.captured == "" {
		t.Fatalf("unexpected WAL state after close: %+v", got)
	}
	if trigger := manifestTrigger(t, got.captured); trigger != "close" {
		t.Fatalf("close capture manifest trigger = %q, want close", trigger)
	}
}

// Verifies that close refuses to finish when a lost WAL cannot be captured, retains the writer, and succeeds once capture works.
func TestCloseRefusesToSettleALostLogWithoutACopy(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	held := walOf(st).sidecars["-wal"]
	loseLog(st, "-wal", "-shm")
	err := st.Close()
	if _, uncaptured := errors.AsType[*sqlitex.CaptureError](err); !uncaptured || !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("close without matching descriptor returned %v", err)
	}
	st.mu.Lock()
	open := st.db != nil && st.reader != nil
	st.mu.Unlock()
	if !open || !writerKept(st) || walOf(st).captured != "" {
		t.Fatalf("refused close left open=%t kept=%t captured=%q", open, writerKept(st), walOf(st).captured)
	}
	if err := st.write(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("write after refused close returned %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-seed'`); n != 1 {
		t.Fatalf("read after refused close counted %d rows, want 1", n)
	}
	if _, listed := sqlitex.OwnDescriptors(); !listed {
		forgetLoss(t, st)
		return
	}
	st.mu.Lock()
	st.wal.sidecars["-wal"] = held
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatalf("second close failed: %v", err)
	}
	got := walOf(st)
	if got.captured == "" || !got.kept || manifestTrigger(t, got.captured) != "close" {
		t.Fatalf("second close left WAL state %+v", got)
	}
	st.mu.Lock()
	closed := st.db == nil && st.reader == nil
	st.mu.Unlock()
	if !closed {
		t.Fatal("second close left handle open")
	}
}
