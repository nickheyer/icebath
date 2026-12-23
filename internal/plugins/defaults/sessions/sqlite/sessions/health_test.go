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

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// uninitialized is the expected probe result for a missing database.
var uninitialized = sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}

// corrupted fails the test unless got reports structural damage on path as writes meet it: degraded, DetailCorrupt, and a halted
// quarantine error (also ErrCorrupt) that names the file and the damage, the classification the gateway's warning words.
func corrupted(t *testing.T, what string, got sessions.Probe, path, damage string) {
	t.Helper()
	if got.Status != sessions.ProbeDegraded || got.Detail != sessions.DetailCorrupt {
		t.Fatalf("%s Probe = %+v, want status %s and detail %s", what, got, sessions.ProbeDegraded, sessions.DetailCorrupt)
	}
	err := got.Err
	if !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, fault.ErrCorrupt) || !errors.Is(err, sessions.ErrHalted) ||
		errors.Is(err, fault.ErrIndexCorrupt) {
		t.Fatalf("%s Probe error = %v, want a halted quarantine of structural damage", what, err)
	}
	if text := err.Error(); !strings.Contains(text, path) || !strings.Contains(text, damage) {
		t.Fatalf("%s Probe error = %q, want it to name %s and %q", what, text, path, damage)
	}
}

// Verifies that Probe and State do not create a missing database file and probe cleanly once written.
func TestProbeOfAMissingFileCreatesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("store created %s before Probe: %v", path, err)
	}
	health := st.Health()
	for range 3 {
		if got := health.Probe(t.Context()); got != uninitialized {
			t.Fatalf("missing file Probe = %+v, want %+v", got, uninitialized)
		}
		if got := health.State(); got != sessions.StateOK {
			t.Fatalf("missing file State = %s, want %s", got, sessions.StateOK)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Probe created %s: %v", path, err)
	}
	if _, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", Surface: "app"}); err != nil {
		t.Fatal(err)
	}
	if got := health.Probe(t.Context()); got != (sessions.Probe{Status: sessions.ProbeOK}) {
		t.Fatalf("initialized store Probe = %+v", got)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Fatalf("initialized store State = %s", got)
	}
}

// Verifies that Probe detects and latches a non-SQLite file so subsequent checks agree without re-reading.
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
	corrupted(t, "non-database", health.Probe(t.Context()), path, "not a database")
	if got := health.State(); got != sessions.StateCorrupt {
		t.Fatalf("State after Probe = %s, want %s", got, sessions.StateCorrupt)
	}
	if _, ok := latched(path); !ok {
		t.Fatal("Probe did not latch the corrupt file")
	}
	corrupted(t, "latched file", health.Probe(t.Context()), path, "not a database")
}

// Verifies that Probe reads the sessions table root and latches structural corruption there.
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
		t.Fatalf("closed store Probe before damage = %+v", got)
	}
	smashRoot(t, path, "sessions")
	corrupted(t, "corrupt sessions table", health.Probe(ctx), path, "malformed")
	if got := health.State(); got != sessions.StateCorrupt {
		t.Fatalf("State after sessions corruption = %s, want %s", got, sessions.StateCorrupt)
	}
	if reason, ok := latched(path); !ok || !strings.Contains(reason, "malformed") {
		t.Fatalf("latched reason = %q (ok=%v), want malformed", reason, ok)
	}
}

// Verifies that structural corruption encountered during a normal reader query latches the path and blocks subsequent writes.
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
		t.Fatalf("open with damaged session_notes failed: %v", err)
	}
	if _, ok := latched(path); ok {
		done()
		t.Fatal("open latched path before any corrupt page was read")
	}
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_notes NOT INDEXED`).Scan(&n)
	done()
	if err == nil {
		t.Fatalf("query on damaged table unexpectedly counted %d rows", n)
	}
	if reason, ok := latched(path); !ok || !strings.Contains(reason, "malformed") {
		t.Fatalf("latched reason after read = %q (ok=%v), want malformed", reason, ok)
	}
	if got := st.Health().State(); got != sessions.StateCorrupt {
		t.Fatalf("State after corrupt read = %s, want %s", got, sessions.StateCorrupt)
	}
	err = st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g5f-after-read', '1')`)
		return err
	})
	if !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, sessions.ErrHalted) {
		t.Fatalf("write after corrupt read returned %v", err)
	}
}

// Verifies that latching a file by one handle causes other handles on that file to halt and reject writes.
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
		t.Fatalf("write to latched file returned %v", err)
	}
	if !st.stopped(path) {
		t.Error("store handle did not halt its own writes")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g5f-after'`); n != 0 {
		t.Errorf("refused write left %d rows", n)
	}
}

// Verifies that structural corruption during a write halts the handle, latches the path, and preserves the underlying SQLite error.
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
		t.Fatalf("write encountering corruption returned %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok {
		t.Errorf("quarantined error did not wrap sqlite.Error: %v", err)
	}
	if _, ok := latched(path); !ok {
		t.Error("write corruption did not latch the file")
	}
	if got := st.Health().State(); got != sessions.StateCorrupt {
		t.Errorf("State after write corruption = %s, want %s", got, sessions.StateCorrupt)
	}
}

// Verifies that Probe reports ProbeDegraded when no database path is configured while State remains StateOK.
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
		t.Fatal("expected missing database path error from config")
	}
	health := st.Health()
	if got := health.Probe(t.Context()); got != (sessions.Probe{Status: sessions.ProbeDegraded, Detail: unset.Error()}) {
		t.Fatalf("unconfigured store Probe = %+v", got)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Fatalf("unconfigured store State = %s, want %s", got, sessions.StateOK)
	}
}

// Verifies that only non-index, non-schema SQLite corruption (or ErrQuarantined) triggers the structural corruption latch.
func TestOnlyStructuralDamageLatches(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	t.Cleanup(func() { unlatch(path) })
	_, busy := sqliteBusy(t)
	_, schema := sqliteMalformedSchema(t)
	_, index := sqliteIndexCorrupt(t)
	for _, err := range []error{busy, schema, index, errors.New("database disk image is malformed")} {
		if noteDamage(path, err) || structural(err) {
			t.Errorf("%v unexpectedly latched the file", err)
		}
	}
	if _, ok := latched(path); ok {
		t.Fatal("file latched without structural corruption")
	}
	_, corrupt := sqliteCorrupt(t)
	if !noteDamage(path, corrupt) {
		t.Fatalf("%v did not latch the file", corrupt)
	}
	first, ok := latched(path)
	if !ok || !strings.Contains(first, "malformed") {
		t.Fatalf("latched reason = %q (ok=%v), want malformed", first, ok)
	}
	_, garbage := sqliteNotADatabase(t)
	if !noteDamage(path, garbage) {
		t.Fatalf("%v did not latch the file", garbage)
	}
	if again, _ := latched(path); again != first {
		t.Errorf("second corruption overwrote first reason %q with %q", first, again)
	}
	if !structural(&fault.StoreError{Kind: fault.ErrQuarantined}) {
		t.Error("ErrQuarantined was not classified as structural")
	}
}

// Verifies that the corruption latch normalizes path spellings, isolates distinct files, and clears on unlatch.
func TestTheLatchIsKeptByFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	t.Cleanup(func() { unlatch(path) })
	latch(path, "first error")
	latch(dir+string(filepath.Separator)+"."+string(filepath.Separator)+"sessions.db", "second error")
	if reason, ok := latched(dir + string(filepath.Separator) + "." + string(filepath.Separator) + "sessions.db"); !ok || reason != "first error" {
		t.Fatalf("alternate path spelling returned %q (ok=%v), want first error", reason, ok)
	}
	if _, ok := latched(filepath.Join(dir, "other.db")); ok {
		t.Fatal("unrelated file was latched")
	}
	unlatch(path)
	if _, ok := latched(path); ok {
		t.Fatal("unlatch did not clear latched path")
	}
}

// Verifies State, quarantined, and damaged behavior across corrupt and replaced halts.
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
		t.Errorf("State for corrupt-halted handle = %s, want %s", got, sessions.StateCorrupt)
	}
	stop(replaced())
	if got := health.State(); got != sessions.StateOK {
		t.Errorf("State for replaced-halted handle = %s, want %s", got, sessions.StateOK)
	}
	_, corrupt := sqliteCorrupt(t)
	err = quarantined(path, corrupt)
	if !errors.Is(err, sessions.ErrHalted) || !errors.Is(err, fault.ErrQuarantined) || !errors.Is(err, fault.ErrCorrupt) {
		t.Errorf("quarantined returned %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok || !structural(err) || classify(err) != fault.CauseCorrupt {
		t.Errorf("quarantined dropped underlying sqlite.Error: %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("quarantined error omitted path %s: %q", path, err.Error())
	}
	if got := health.State(); got != sessions.StateCorrupt {
		t.Errorf("State after quarantine = %s, want %s", got, sessions.StateCorrupt)
	}
	refused := damaged(path)
	if !errors.Is(refused, fault.ErrQuarantined) || !errors.Is(refused, sessions.ErrHalted) || !strings.Contains(refused.Error(), "malformed") {
		t.Errorf("damaged returned %v", refused)
	}
	unlatch(path)
	if refused := damaged(path); refused != nil {
		t.Errorf("damaged after unlatch returned %v, want nil", refused)
	}
	if got := health.State(); got != sessions.StateOK {
		t.Errorf("State after unlatch = %s, want %s", got, sessions.StateOK)
	}
}

// Verifies kindOf formatting for SQLite codes, extended codes, and unwrapped standard errors.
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
		{fmt.Errorf("probe stopped: %w", context.Canceled), "context canceled"},
	} {
		if got := kindOf(c.err); got != c.want {
			t.Errorf("kindOf(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if got := codeName(1 << 20); got != "SQLite result code 1048576" {
		t.Errorf("unknown codeName = %q", got)
	}
}
