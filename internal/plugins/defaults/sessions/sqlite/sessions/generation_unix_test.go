//go:build linux || darwin

package sessions

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// removeLog removes the log files beside the database the store has open, the way another process that deleted them would, and fails
// the test when the open recorded no log
func removeLog(t *testing.T, st *store) {
	t.Helper()
	wal := walOf(st)
	if _, ok := wal.sidecars["-wal"]; !ok {
		t.Fatalf("the open recorded no log beside %s: %v", st.path, wal.sidecars)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(wal.base + suffix); err != nil {
			t.Fatal(err)
		}
	}
}

// recoveredCount copies the database and the log of a capture folder into a folder of their own, the way the manifest tells a person to,
// and runs the counting query there
func recoveredCount(t *testing.T, folder, name, query string) int {
	t.Helper()
	into := t.TempDir()
	for _, file := range []string{name, name + "-wal"} {
		raw, err := os.ReadFile(filepath.Join(folder, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(into, file), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return rawCount(t, filepath.Join(into, name), query)
}

// A log removed from under the store stops every write through the handle, and the halt keeps the removed log, found among the
// descriptors of this process by its identity, in a capture folder that opens with the rows committed in it. The close keeps the writer
// open, which still holds the removed log, so the next open in this process is refused before SQLite can start a second log at the path
// (upstream test_writer_halts_after_own_wal_unlinked, test_halt_captures_the_exact_retired_generation and
// test_second_sessiondb_open_refuses_and_does_not_mint_wal)
func TestARemovedLogStopsWritesAndRefusesTheNextOpen(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-in-log', '1')`)
	path := st.path
	removeLog(t, st)
	for range 2 {
		if err := st.write(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("a write after the log was removed answered %v", err)
		}
	}
	halted := walOf(st)
	if halted.captured == "" || manifestTrigger(t, halted.captured) != "halt" {
		t.Fatalf("the halt left the generation %+v", halted)
	}
	if n := recoveredCount(t, halted.captured, filepath.Base(path), `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-in-log'`); n != 1 {
		t.Fatalf("the capture holds %d of the row committed in the removed log", n)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("the close of the captured log failed: %v", err)
	}
	if closed := walOf(st); !closed.kept || closed.captured != halted.captured {
		t.Fatalf("the close left the generation %+v, want the writer kept and the one capture %s", closed, halted.captured)
	}
	_, _, err := st.read(t.Context())
	if _, held := errors.AsType[*sqlitex.HeldGeneration](err); !held || !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("an open while this process holds the removed log answered %v", err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused open left a log at the path (%v)", err)
	}
}

// A log removed while no write ran is found by the close, which keeps it in a capture folder named for the close before the handle lets
// go (upstream test_close_captures_when_the_loss_is_first_seen_at_close)
func TestCloseKeepsALogRemovedBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-in-log', '1')`)
	path := st.path
	removeLog(t, st)
	if err := st.Close(); err != nil {
		t.Fatalf("the close that found the log removed failed: %v", err)
	}
	got := walOf(st)
	if !got.lost || !got.kept || got.captured == "" || manifestTrigger(t, got.captured) != "close" {
		t.Fatalf("the close left the generation %+v", got)
	}
	if n := recoveredCount(t, got.captured, filepath.Base(path), `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-in-log'`); n != 1 {
		t.Fatalf("the capture holds %d of the row committed in the removed log", n)
	}
}
