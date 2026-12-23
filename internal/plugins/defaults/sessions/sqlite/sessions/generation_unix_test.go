//go:build linux || darwin

package sessions

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// removeLog unlinks the WAL and SHM sidecars for st's open database, failing if none were recorded.
func removeLog(t *testing.T, st *store) {
	t.Helper()
	wal := walOf(st)
	if _, ok := wal.sidecars["-wal"]; !ok {
		t.Fatalf("no WAL sidecar recorded beside %s: %v", st.path, wal.sidecars)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(wal.base + suffix); err != nil {
			t.Fatal(err)
		}
	}
}

// recoveredCount copies the captured database and WAL into an isolated directory and runs query.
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

// Verifies that unlinking the WAL halts writes, captures the retired generation, retains the writer, and blocks subsequent opens.
func TestARemovedLogStopsWritesAndRefusesTheNextOpen(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-seed', '1')`)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-in-log', '1')`)
	path := st.path
	removeLog(t, st)
	for range 2 {
		if err := st.write(t.Context(), func(*sql.Tx) error { return nil }); !errors.Is(err, fault.ErrDeletedWAL) {
			t.Fatalf("write after WAL removal returned %v", err)
		}
	}
	halted := walOf(st)
	if halted.captured == "" || manifestTrigger(t, halted.captured) != "halt" {
		t.Fatalf("unexpected WAL state after halt: %+v", halted)
	}
	if n := recoveredCount(t, halted.captured, filepath.Base(path), `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-in-log'`); n != 1 {
		t.Fatalf("captured database has %d matching rows, want 1", n)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close of captured WAL failed: %v", err)
	}
	if closed := walOf(st); !closed.kept || closed.captured != halted.captured {
		t.Fatalf("close left WAL state %+v, want writer kept and capture %s", closed, halted.captured)
	}
	_, _, err := st.read(t.Context())
	if _, held := errors.AsType[*sqlitex.HeldGeneration](err); !held || !errors.Is(err, fault.ErrDeletedWAL) {
		t.Fatalf("open while holding unlinked WAL returned %v", err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused open created a WAL sidecar (%v)", err)
	}
}

// Verifies that close captures an unlinked WAL with trigger "close" when no write ran before closing.
func TestCloseKeepsALogRemovedBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-in-log', '1')`)
	path := st.path
	removeLog(t, st)
	if err := st.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
	got := walOf(st)
	if !got.lost || !got.kept || got.captured == "" || manifestTrigger(t, got.captured) != "close" {
		t.Fatalf("close left WAL state %+v", got)
	}
	if n := recoveredCount(t, got.captured, filepath.Base(path), `SELECT COUNT(*) FROM state_meta WHERE key = 'k14-in-log'`); n != 1 {
		t.Fatalf("captured database has %d matching rows, want 1", n)
	}
}
