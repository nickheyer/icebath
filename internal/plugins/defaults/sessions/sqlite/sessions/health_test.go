package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The probe and the state of a store whose file is not there yet
var (
	uninitialized = sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}
	corrupted     = sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}
)

// A store whose file is not there yet probes as not made, as often as it is asked, and neither the probe nor the state makes the file.
// Once a session is written the probe reads the file cleanly
func TestProbeOfAMissingFileCreatesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the store made %s before the probe: %v", path, err)
	}
	health := st.Health()
	for range 3 {
		if got := health.Probe(t.Context()); got != uninitialized {
			t.Fatalf("a store without a file probes %+v", got)
		}
		if got := health.State(); got != sessions.StateOK {
			t.Fatalf("a store without a file is %s", got)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the probe made %s: %v", path, err)
	}
	if _, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if got := health.Probe(t.Context()); got != (sessions.Probe{Status: sessions.ProbeOK}) {
		t.Fatalf("a written store probes %+v", got)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Fatalf("a written store is %s", got)
	}
}

// A file that is not a database probes as damaged before the store ever opened it, and the probe latches it, so the state agrees and a
// later probe answers without a read
func TestProbeLatchesAFileThatIsNotADatabase(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	if err := os.WriteFile(path, bytes.Repeat([]byte("this is not sqlite"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	health := st.Health()
	if got := health.Probe(t.Context()); got != corrupted {
		t.Fatalf("a file that is not a database probes %+v", got)
	}
	if got := health.State(); got != sessions.StateCorrupt {
		t.Fatalf("the probe left the state %s", got)
	}
	if _, ok := latched(path); !ok {
		t.Fatal("the probe did not latch the file")
	}
	if got := health.Probe(t.Context()); got != corrupted {
		t.Fatalf("a latched file probes %+v", got)
	}
}

// The probe reads the sessions table itself, so damage at the root of the table latches the file, and the state and the probe agree
func TestProbeReadsTheSessionsTable(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for range 3 {
		if _, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
			t.Fatal(err)
		}
	}
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	health := st.Health()
	if got := health.Probe(ctx); got != (sessions.Probe{Status: sessions.ProbeOK}) {
		t.Fatalf("the closed store probes %+v before the damage", got)
	}
	smashRoot(t, path, "sessions")
	if got := health.Probe(ctx); got != corrupted {
		t.Fatalf("a damaged sessions table probes %+v", got)
	}
	if got := health.State(); got != sessions.StateCorrupt {
		t.Fatalf("the damage left the state %s", got)
	}
	if reason, ok := latched(path); !ok || !strings.Contains(reason, "malformed") {
		t.Fatalf("the latch holds %q (%v)", reason, ok)
	}
}

// A store read that meets damage at the root of a table latches the file at the reader connection, although the read handles the error
// itself and neither a write nor the probe met the damage, so the state says damaged and the next write is refused (upstream
// test_a_real_read_on_a_damaged_btree_latches)
func TestAReadOnADamagedTableLatches(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-open', '1')`)
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.mended(path) })
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	smashRoot(t, path, "session_notes")
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatalf("the store did not open a file whose notes table is damaged: %v", err)
	}
	if _, ok := latched(path); ok {
		done()
		t.Fatal("the open latched the file before a read met the damage")
	}
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_notes NOT INDEXED`).Scan(&n)
	done()
	if err == nil {
		t.Fatalf("a read of the damaged table counted %d rows", n)
	}
	if reason, ok := latched(path); !ok || !strings.Contains(reason, "malformed") {
		t.Fatalf("the read left the latch %q (%v)", reason, ok)
	}
	if got := st.Health().State(); got != sessions.StateCorrupt {
		t.Fatalf("the read left the state %s", got)
	}
	err = st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g5f-after-read', '1')`)
		return err
	})
	if !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, sessions.ErrHalted) {
		t.Fatalf("a write after a read met the damage answered %v", err)
	}
}

// A store whose file another opener of the process latched refuses its next write with the quarantine, which the agent sets its messages
// aside on, stops its own writes and writes nothing (upstream test_fresh_handle_refuses_writes_with_state_db_corrupt_error)
func TestALatchedFileRefusesTheWritesOfAnotherHandle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-before', '1')`)
	path := st.path
	t.Cleanup(func() { st.mended(path) })
	_, corrupt := sqliteCorrupt(t)
	if !noteDamage(path, corrupt) {
		t.Fatalf("%v did not latch the file", corrupt)
	}
	err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g5f-after', '1')`)
		return err
	})
	if !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, sessions.ErrHalted) || classify(err) != fault.CauseCorrupt {
		t.Fatalf("a write to the latched file answered %v", err)
	}
	if !st.stopped(path) {
		t.Error("the handle did not stop its own writes")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g5f-after'`); n != 0 {
		t.Errorf("the refused write left %d rows", n)
	}
}

// Structural damage that a write meets stops the writes of the handle and latches the file for every opener of the process, with SQLite's
// error kept in the chain of the quarantine (upstream test_quarantine_on_one_handle_publishes_the_latch)
func TestAWriteThatMeetsDamagePublishesTheLatch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-first', '1')`)
	path := st.path
	t.Cleanup(func() { st.mended(path) })
	_, corrupt := sqliteCorrupt(t)
	err := st.write(ctx, func(*sql.Tx) error { return corrupt })
	if !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, sessions.ErrHalted) {
		t.Fatalf("a write that met damage answered %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok {
		t.Errorf("the quarantine lost SQLite's error: %v", err)
	}
	if _, ok := latched(path); !ok {
		t.Error("the quarantine did not latch the file")
	}
	if got := st.Health().State(); got != sessions.StateCorrupt {
		t.Errorf("the quarantine left the state %s", got)
	}
}

// A store whose settings name no database file probes as degraded with the reason in the detail, and its state is not damaged
func TestProbeOfAStoreWithoutAFile(t *testing.T) {
	t.Parallel()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: sessionsconfig.Key, Title: "Sessions"}, {Key: sqliteconfig.Key, Parent: sessionsconfig.Key,
		Title: "SQLite", Settings: []config.Setting{{Key: sqliteconfig.Path, Title: "Database file", Default: ""}}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	st := &store{config: cfg}
	_, unset := st.file()
	if unset == nil {
		t.Fatal("the settings name a database file")
	}
	health := st.Health()
	if got := health.Probe(t.Context()); got != (sessions.Probe{Status: sessions.ProbeDegraded, Detail: unset.Error()}) {
		t.Fatalf("a store without a file probes %+v", got)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Fatalf("a store without a file is %s", got)
	}
}

// Only structural damage latches: contention, a malformed catalog and index damage leave the latch alone, and so do the words of damage
// that SQLite did not raise. The first reason stays, and the store's own quarantine is structural
func TestOnlyStructuralDamageLatches(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	t.Cleanup(func() { unlatch(path) })
	_, busy := sqliteBusy(t)
	_, schema := sqliteMalformedSchema(t)
	_, index := sqliteIndexCorrupt(t)
	for _, err := range []error{busy, schema, index, errors.New("database disk image is malformed")} {
		if noteDamage(path, err) || structural(err) {
			t.Errorf("%v latched the file", err)
		}
	}
	if _, ok := latched(path); ok {
		t.Fatal("the file is latched without structural damage")
	}
	_, corrupt := sqliteCorrupt(t)
	if !noteDamage(path, corrupt) {
		t.Fatalf("%v did not latch the file", corrupt)
	}
	first, ok := latched(path)
	if !ok || !strings.Contains(first, "malformed") {
		t.Fatalf("the latch holds %q (%v)", first, ok)
	}
	_, garbage := sqliteNotADatabase(t)
	if !noteDamage(path, garbage) {
		t.Fatalf("%v did not latch the file", garbage)
	}
	if again, _ := latched(path); again != first {
		t.Errorf("the latch took %q over the first reason %q", again, first)
	}
	if !structural(&fault.StoreError{Kind: fault.ErrQuarantined}) {
		t.Error("the quarantine is not structural")
	}
}

// The latch belongs to the file: another spelling of the same path finds it, another file does not, and unlatch forgets it
func TestTheLatchIsKeptByFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	t.Cleanup(func() { unlatch(path) })
	latch(path, "the first damage")
	latch(dir+string(filepath.Separator)+"."+string(filepath.Separator)+"sessions.db", "the second damage")
	if reason, ok := latched(dir + string(filepath.Separator) + "." + string(filepath.Separator) + "sessions.db"); !ok || reason != "the first damage" {
		t.Fatalf("another spelling of the file finds %q (%v)", reason, ok)
	}
	if _, ok := latched(filepath.Join(dir, "other.db")); ok {
		t.Fatal("another file is latched")
	}
	unlatch(path)
	if _, ok := latched(path); ok {
		t.Fatal("unlatch kept the damage")
	}
}

// A handle that stopped its writes for structural damage reports it in the state, and one stopped for a replaced file does not. The
// quarantine latches the file, every later write to it is refused with the same kind until it is unlatched, and the state follows
func TestStoppedHandleAndQuarantine(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	stop := func(halted error) {
		st.mu.Lock()
		st.path, st.halted = path, halted
		st.mu.Unlock()
	}
	t.Cleanup(func() {
		unlatch(path)
		st.mu.Lock()
		st.path, st.halted = "", nil
		st.mu.Unlock()
	})
	health := st.Health()
	stop(sessions.Halted(fmt.Errorf(corruptText, path, "database disk image is malformed")))
	if got := health.State(); got != sessions.StateCorrupt {
		t.Errorf("a handle stopped for damage is %s", got)
	}
	stop(replaced())
	if got := health.State(); got != sessions.StateOK {
		t.Errorf("a handle stopped for a replaced file is %s", got)
	}
	_, corrupt := sqliteCorrupt(t)
	err = quarantined(path, corrupt)
	if !errors.Is(err, sessions.ErrHalted) || !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, fault.ErrCorrupt) {
		t.Errorf("the quarantine is %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok || !structural(err) || classify(err) != fault.CauseCorrupt {
		t.Errorf("the quarantine lost its damage: %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("the quarantine does not name the file: %q", err.Error())
	}
	if got := health.State(); got != sessions.StateCorrupt {
		t.Errorf("a quarantined file is %s", got)
	}
	refused := damaged(path)
	if !errors.Is(refused, fault.ErrQuarantined) || !errors.Is(refused, sessions.ErrHalted) || !strings.Contains(refused.Error(), "malformed") {
		t.Errorf("a write to the latched file is refused with %v", refused)
	}
	unlatch(path)
	if refused := damaged(path); refused != nil {
		t.Errorf("a write to an unlatched file is refused with %v", refused)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Errorf("an unlatched file is %s", got)
	}
}

// The probe names what failed by SQLite's name for the code, the primary code's name for an extended code SQLite names no other way, and
// the root of the chain for an error SQLite did not raise
func TestKindNamesTheFailure(t *testing.T) {
	t.Parallel()
	_, busy := sqliteBusy(t)
	_, index := sqliteIndexCorrupt(t)
	_, missing := sqliteCantOpen(t)
	for _, c := range []struct {
		err  error
		want string
	}{
		{busy, "SQLITE_BUSY"},
		{index, "SQLITE_CORRUPT"},
		{missing, "SQLITE_CANTOPEN"},
		{&fs.PathError{Op: "stat", Path: "/data/sessions.db", Err: fs.ErrPermission}, "permission denied"},
		{fmt.Errorf("the probe stopped: %w", context.Canceled), "context canceled"},
	} {
		if got := kindOf(c.err); got != c.want {
			t.Errorf("kindOf(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if got := codeName(1 << 20); got != "SQLite result code 1048576" {
		t.Errorf("a code SQLite does not name is %q", got)
	}
}
