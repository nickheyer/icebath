package sessions

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/launch"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// quietStore opens a temporary store with one session and three messages and closes it so no handle remains open.
func quietStore(t *testing.T) (*store, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	id := madeSession(t, st)
	exec := storeExec(t, st)
	for i := range 3 {
		exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', ?, ?, ?)`, id,
			fmt.Sprintf("idle message %d", i), float64(i+1), fmt.Sprintf("idle-uid-%d", i))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	return st, path
}

// notADatabase writes non-SQLite bytes to path.
func notADatabase(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("this is not a database"), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
}

// writeRefused reports whether an uncontended BEGIN IMMEDIATE fails with a write lock error on path.
func writeRefused(t *testing.T, path string) bool {
	t.Helper()
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		return true
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		return true
	}
	if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	return false
}

// Admin probes on an unheld database succeed cleanly with zero holders, valid integrity, healthy write probes, and tracked ReadPools.
func TestAdminProbesAQuietFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	madeSession(t, st)
	if !slices.ContainsFunc(ReadPools(), func(pool ReadPool) bool { return pool.Path == fsx.Resolved(path) && pool.Cap == readPool }) {
		t.Fatalf("open file readers missing from %+v", ReadPools())
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	if !st.Capabilities().Admin {
		t.Fatal("store does not declare Admin capability")
	}
	a := st.Admin()
	if held := a.ForeignHolders(); len(held) != 0 {
		t.Fatalf("closed file unexpected holders: %+v", held)
	}
	if err := a.HeldRefusal("Testing", false); err != nil {
		t.Fatalf("closed file refused: %v", err)
	}
	if a.LiveWriter(ctx) {
		t.Fatal("closed file reported live writer")
	}
	if retired := a.DeletedSidecars(); len(retired) != 0 {
		t.Fatalf("closed file unexpected deleted sidecars: %+v", retired)
	}
	count, counted := a.HolderCount()
	if want, wantCounted := sqlitex.CountHolders(path); count != want || counted != wantCounted {
		t.Fatalf("HolderCount = %d (%v), want %d (%v)", count, counted, want, wantCounted)
	}
	if verdict := a.OpensCleanly(ctx); !verdict.Healthy() {
		t.Fatalf("OpensCleanly = %+v", verdict)
	}
	if a.StructuralDamage(ctx) {
		t.Fatal("sound file reported structural damage")
	}
	if got := a.IntegrityCheck(ctx, 0); got != sessions.IntegrityOK {
		t.Fatalf("IntegrityCheck(0) = %q", got)
	}
	if got := a.IntegrityCheck(ctx, time.Minute); got != sessions.IntegrityOK {
		t.Fatalf("IntegrityCheck(1m) = %q", got)
	}
	if mode, ok := a.JournalMode(ctx); !ok || mode != sqliteconfig.WAL {
		t.Fatalf("JournalMode = %q, %v", mode, ok)
	}
	if verdict, err := a.WriteHealth(ctx, false); err != nil || !verdict.Healthy() {
		t.Fatalf("WriteHealth = %+v, %v", verdict, err)
	}
	if n, err := a.SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("SessionRows = %d, %v", n, err)
	}
	if rows, messages, ok := a.RowCounts(ctx); !ok || rows != 1 || messages != int64(rawCount(t, path, `SELECT COUNT(*) FROM messages`)) {
		t.Fatalf("RowCounts = %d, %d, %v", rows, messages, ok)
	}
	stamp, ok := a.ChangeStamp()
	if want, _ := changeStamp(path); !ok || stamp != want || stamp == 0 {
		t.Fatalf("ChangeStamp = %d, %v", stamp, ok)
	}
	if present, err := a.LedgerTable(ctx, path); err != nil || !present {
		t.Fatalf("LedgerTable = %v, %v", present, err)
	}
	if rows, err := a.LedgerRows(ctx, path); err != nil || rows {
		t.Fatalf("LedgerRows = %v, %v", rows, err)
	}
}

// Missing database files report IntegrityAbsent, zero EpochFloor, unknown counts/stamps, and message-only Preflight without creating a file.
func TestAdminLeavesAMissingFileAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	a := st.Admin()
	if got := a.IntegrityCheck(ctx, 0); got != sessions.IntegrityAbsent {
		t.Fatalf("missing file IntegrityCheck = %q", got)
	}
	if floor, err := a.EpochFloor(ctx); err != nil || floor != 0 {
		t.Fatalf("missing file EpochFloor = %d, %v", floor, err)
	}
	if _, _, ok := a.RowCounts(ctx); ok {
		t.Fatal("missing file reported row counts")
	}
	if _, ok := a.ChangeStamp(); ok {
		t.Fatal("missing file reported change stamp")
	}
	if snapshot, err := a.Preflight(ctx); err != nil || snapshot.Path != "" || snapshot.Message == "" {
		t.Fatalf("missing file Preflight = %+v, %v", snapshot, err)
	}
	diagnosis, err := a.Diagnose(ctx, &sessionsv1.DiagnoseRequest{DeadlineSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	if diagnosis.GetQuickCheck() != sessions.IntegrityAbsent || diagnosis.GetJournalMode() != "" || diagnosis.GetWriteHealthy() ||
		diagnosis.GetChangeStampKnown() {
		t.Fatalf("missing file Diagnose = %+v", diagnosis)
	}
	if fsx.Lexists(path) {
		t.Fatalf("admin probes created %s", path)
	}
}

// doctorStaleSegment inserts a conflicting FTS segment entry so writes fail while reads continue working.
func doctorStaleSegment(t *testing.T, path string) {
	t.Helper()
	used := map[int]bool{}
	for segment := range rawCount(t, path, `SELECT COALESCE(MAX(segid), 0) FROM messages_fts_idx`) + 1 {
		used[segment] = rawCount(t, path, `SELECT COUNT(*) FROM messages_fts_idx WHERE segid = ?`, segment) > 0
	}
	stale := 1
	for used[stale] {
		stale++
	}
	rawRun(t, path, fmt.Sprintf(`INSERT INTO messages_fts_idx(segid, term, pgno) VALUES (%d, X'', 2)`, stale))
}

// Health probes distinguish healthy stores, non-structural FTS damage, and structural table corruption.
func TestAdminProbesTheDamageKinds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, c := range []struct {
		name       string
		damage     func(t *testing.T, path string)
		structural bool
	}{
		{"no damage", nil, false},
		{"a stale search index segment", doctorStaleSegment, false},
		{"a torn sessions table", smashSessions, true},
	} {
		st, path, _ := repairFixture(t)
		if c.damage != nil {
			c.damage(t, path)
		}
		a := st.Admin()
		if verdict := a.OpensCleanly(ctx); verdict.Healthy() != (c.damage == nil) || verdict.Unavailable {
			t.Errorf("%s OpensCleanly = %+v", c.name, verdict)
		}
		if got := a.StructuralDamage(ctx); got != c.structural {
			t.Errorf("%s StructuralDamage = %v", c.name, got)
		}
		for _, deadline := range []time.Duration{0, time.Minute} {
			check := a.IntegrityCheck(ctx, deadline)
			switch {
			case strings.HasPrefix(check, sessions.IntegrityIncomplete), strings.HasPrefix(check, sessions.IntegrityFailed),
				c.damage == nil && check != sessions.IntegrityOK, c.structural && check == sessions.IntegrityOK:
				t.Errorf("%s IntegrityCheck(%s) = %q", c.name, deadline, check)
			}
		}
	}
}

// Exceeding the integrity check deadline returns IntegrityIncomplete with the elapsed budget.
func TestIntegrityCheckStopsAtItsDeadline(t *testing.T) {
	t.Parallel()
	st, _ := quietStore(t)
	got := st.Admin().IntegrityCheck(t.Context(), time.Nanosecond)
	if !strings.HasPrefix(got, sessions.IntegrityIncomplete+": exceeded ") || !strings.HasSuffix(got, "s") {
		t.Fatalf("timed-out IntegrityCheck = %q", got)
	}
}

// Diagnose populates all health fields on an unheld file without advancing ChangeStamp and rejects unknown profiles.
func TestDiagnoseFillsTheRecord(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	a := st.Admin()
	before, _ := changeStamp(path)
	diagnosis, err := a.Diagnose(ctx, &sessionsv1.DiagnoseRequest{DeadlineSeconds: 30, Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	stamp, _ := changeStamp(path)
	if stamp != before {
		t.Errorf("Diagnose changed ChangeStamp from %d to %d", before, stamp)
	}
	if len(diagnosis.GetDeletedSidecars()) != 0 || diagnosis.GetQuickCheck() != sessions.IntegrityOK ||
		diagnosis.GetJournalMode() != sqliteconfig.WAL || !diagnosis.GetWriteHealthy() || diagnosis.GetWriteUnavailable() ||
		diagnosis.GetWriteHealth() != "" || diagnosis.GetStructuralDamage() || !diagnosis.GetChangeStampKnown() ||
		diagnosis.GetChangeStamp() != stamp || len(diagnosis.GetHolders()) != 0 {
		t.Fatalf("Diagnose on sound file = %+v", diagnosis)
	}
	if _, err := a.Diagnose(ctx, &sessionsv1.DiagnoseRequest{Profile: "nobody-has-this-profile"}); err == nil {
		t.Fatal("Diagnose accepted unknown profile")
	}
}

// ChangeStamp returns the max database mtime and any non-empty WAL mtime, ignoring header-only WAL files.
func TestChangeStampCountsOnlyALogWithFrames(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	wal := path + "-wal"
	if _, ok := changeStamp(path); ok {
		t.Fatal("missing file reported change stamp")
	}
	stamped := func(file string, at time.Time, size int) {
		t.Helper()
		if err := os.WriteFile(file, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	reads := func(when string, want time.Time) {
		t.Helper()
		if stamp, ok := changeStamp(path); !ok || stamp != want.UnixNano() {
			t.Fatalf("%s: ChangeStamp = %d, %v, want %d", when, stamp, ok, want.UnixNano())
		}
	}
	written := time.Unix(1_700_000_000, 0)
	stamped(path, written, 4096)
	reads("with no log", written)
	for _, size := range []int{0, walHeader} {
		stamped(wal, written.Add(time.Hour), size)
		reads(fmt.Sprintf("with a newer log of %d bytes", size), written)
	}
	framed := written.Add(2 * time.Hour)
	stamped(wal, framed, walHeader+1)
	reads("with a newer log containing a frame", framed)
	newer := written.Add(3 * time.Hour)
	stamped(path, newer, 4096)
	reads("with a database newer than its log", newer)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reads("with a log containing a frame and no database", framed)
	stamped(wal, framed, 0)
	if stamp, ok := changeStamp(path); ok {
		t.Fatalf("empty WAL without database returned change stamp %d", stamp)
	}
}

// SetJournalMode switches between delete and wal on unheld files, returns identical modes when unchanged, and rejects invalid modes or non-databases.
func TestSetJournalModeSwitchesAQuietFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	a := st.Admin()
	if before, after, err := a.SetJournalMode(ctx, "DELETE", false); err != nil || before != sqliteconfig.WAL || after != sqliteconfig.Delete {
		t.Fatalf("switch to delete = %q, %q, %v", before, after, err)
	}
	if mode, known, err := headerJournal(path); err != nil || !known || mode != sqliteconfig.Delete {
		t.Fatalf("headerJournal after delete switch = %q, %v, %v", mode, known, err)
	}
	if mode, ok := a.JournalMode(ctx); !ok || mode != sqliteconfig.Delete {
		t.Fatalf("JournalMode after delete switch = %q, %v", mode, ok)
	}
	if before, after, err := a.SetJournalMode(ctx, "delete", false); err != nil || before != sqliteconfig.Delete || after != before {
		t.Fatalf("no-op switch = %q, %q, %v", before, after, err)
	}
	if _, _, err := a.SetJournalMode(ctx, "memory", false); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("invalid journal mode = %v, want ErrPermanent", err)
	}
	if before, after, err := a.SetJournalMode(ctx, "wal", false); err != nil && !strings.Contains(err.Error(), "virtual machine") {
		t.Fatalf("switch back to wal = %v", err)
	} else if err == nil && (before != sqliteconfig.Delete || after != sqliteconfig.WAL) {
		t.Fatalf("switch back to wal = %q, %q", before, after)
	}

	other, _ := openTestStore(t, t.TempDir())
	damaged, err := other.file()
	if err != nil {
		t.Fatal(err)
	}
	notADatabase(t, damaged)
	if _, _, err := other.Admin().SetJournalMode(ctx, "wal", false); !errors.Is(err, fault.ErrPermanent) ||
		!strings.Contains(err.Error(), "not a session database") {
		t.Fatalf("non-database SetJournalMode = %v", err)
	}
}

// resetBug identifies SQLite 3.7.0-3.51.2 (excluding 3.44.6+ and 3.50.7+) and unparseable versions as affected.
func TestResetBugVersions(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]bool{
		"3.6.23": false, "3.7.0": true, "3.44.5": true, "3.44.6": false, "3.44.9": false, "3.45.0": true, "3.50.6": true, "3.50.7": false,
		"3.51.0": true, "3.51.2": true, "3.51.3": false, "3.53.4": false, "4.0": false, "": true, "3": true, "3.x.1": true, "3.1.2.3": true,
	} {
		if got := resetBug(version); got != want {
			t.Errorf("resetBug(%q) = %v, want %v", version, got, want)
		}
	}
	if resetBug(sqliteVersion(t.Context())) {
		t.Fatalf("bundled SQLite %s has WAL reset bug", sqliteVersion(t.Context()))
	}
}

// doctorLeftFrames stages committed uncheckpointed WAL frames at path with no open handles.
func doctorLeftFrames(t *testing.T, path string) {
	t.Helper()
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{"CREATE TABLE doctor_filler (x BLOB)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 50) INSERT INTO doctor_filler SELECT randomblob(4000) FROM n"} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	saved := map[string][]byte{}
	for _, member := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(member)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		saved[member] = data
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for member, data := range saved {
		if err := os.WriteFile(member, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path + "-shm"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// Exclusive blocks external writers until its idempotent release runs and allows CheckpointPassive to flush WAL frames into the database.
func TestExclusiveGuardKeepsWritersOut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	doctorLeftFrames(t, path)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	guard, release, err := st.Admin().Exclusive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !writeRefused(t, path) {
		release()
		t.Fatal("another connection acquired a write lock while exclusive lock was active")
	}
	if err := guard.CheckpointPassive(ctx); err != nil {
		release()
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		release()
		t.Fatal(err)
	}
	if after.Size() <= before.Size() {
		release()
		t.Fatalf("database size %d after checkpoint <= before %d", after.Size(), before.Size())
	}
	release()
	release()
	if writeRefused(t, path) {
		t.Fatal("write lock still refused after exclusive lock released")
	}
	if n, err := st.Admin().SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("SessionRows after exclusive lock = %d, %v", n, err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("doctor_filler count = %d after checkpoint, want 50", n)
	}
}

// External locks block Exclusive with ErrContention wrapping SQLite busy errors until released.
func TestExclusiveGuardRefusesAHeldFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	guard, release, err := st.Admin().Exclusive(ctx)
	if guard != nil || release != nil || !errors.Is(err, fault.ErrContention) {
		t.Fatalf("contended Exclusive = %v, %v", guard, err)
	}
	if _, ok := errors.AsType[*sqlitex.Contended](err); !ok {
		t.Fatalf("Exclusive error %v does not wrap sqlitex.ErrBusy", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if n, err := st.Admin().SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("SessionRows after refused Exclusive = %d, %v", n, err)
	}
}

// IntegrityCheck acquires, renews, and stops a startup watchdog progress lease while running.
func TestIntegrityCheckUnderAWatchdog(t *testing.T) {
	t.Parallel()
	_, path := quietStore(t)
	watchdog := launch.NewStartup()
	ctx := launch.WithStartup(t.Context(), watchdog)
	watchdog.Arm(time.Hour)
	defer watchdog.Disarm()
	if got := integrityCheck(ctx, path, time.Minute); got != sessions.IntegrityOK {
		t.Fatalf("watchdog IntegrityCheck = %q", got)
	}
	stop := leaseWhile(ctx, integrityPhase, integrityLease)
	stop()
	stop()
}

// EpochFloor returns 0 for missing or empty databases and guides corrupt files toward /storage rescue on restore.
func TestEpochFloorOfFilesWithoutEpochs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	a := st.Admin()
	if floor, err := a.EpochFloor(ctx); err != nil || floor != 0 {
		t.Fatalf("empty file EpochFloor = %d, %v", floor, err)
	}
	notADatabase(t, path)
	floor, err := a.EpochFloor(ctx)
	if err == nil || !errors.Is(err, fault.ErrCorrupt) || !strings.Contains(err.Error(), "/storage rescue") {
		t.Fatalf("non-database EpochFloor = %d, %v", floor, err)
	}
}

// VerifyFile passes complete copies (above and below limit) and rejects missing, truncated, corrupt, and header-only files with sizes when present.
func TestVerifyFileChecksAnArchivedCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := quietStore(t)
	a := st.Admin()
	dir := t.TempDir()
	copied := filepath.Join(dir, "copy.db")
	if ok, err := a.BackupTo(ctx, copied, 0); err != nil || !ok {
		t.Fatalf("BackupTo = %v, %v", ok, err)
	}
	info, err := os.Stat(copied)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{0, 1} {
		if got := a.VerifyFile(ctx, copied, limit); !got.Valid || !got.Sized || got.Size != info.Size() || got.Message == "" {
			t.Fatalf("VerifyFile(limit=%d) = %+v", limit, got)
		}
	}
	if got := a.VerifyFile(ctx, filepath.Join(dir, "missing.db"), 0); got.Valid || got.Sized || got.Message == "" {
		t.Fatalf("missing file VerifyFile = %+v", got)
	}
	files := map[string][]byte{
		"small.db":       []byte("SQLite"),
		"garbage.db":     bytes.Repeat([]byte{1}, 200),
		"header-only.db": append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte{0xff}, 4080)...),
	}
	for name, data := range files {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int64{0, 1} {
			if got := a.VerifyFile(ctx, file, limit); got.Valid || !got.Sized || got.Size != int64(len(data)) || got.Message == "" {
				t.Errorf("%s with the limit %d is %+v", name, limit, got)
			}
		}
	}
}

// Preflight creates verified backups atomically and retains only the newest two backups.
func TestPreflightKeepsTheNewestTwo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	a := st.Admin()
	for range 3 {
		snapshot, err := a.Preflight(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Path == "" || snapshot.Bytes <= 0 || !fsx.IsFile(snapshot.Path) {
			t.Fatalf("Preflight = %+v", snapshot)
		}
		if got := rawCount(t, snapshot.Path, `SELECT COUNT(*) FROM sessions`); got != 1 {
			t.Fatalf("Preflight backup contains %d sessions", got)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var kept, staged int
	for _, entry := range entries {
		switch name := entry.Name(); {
		case !strings.HasPrefix(name, filepath.Base(path)+emergencyInfix):
		case strings.HasSuffix(name, ".bak"):
			kept++
		case strings.Contains(name, ".partial"):
			staged++
		}
	}
	if kept != emergencyKept || staged != 0 {
		t.Fatalf("%d backups and %d staging files remaining", kept, staged)
	}
}

// RestoreFrom restores snapshot pages in place, executes the pre-restore callback once, prevents EpochFloor regression, preserves file mode, and leaves snapshot intact.
func TestRestoreKeepsTheEpochFloor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	madeSession(t, st)
	first, err := st.Epochs().BeginEpoch(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	a := st.Admin()
	if floor, err := a.EpochFloor(ctx); err != nil || floor != int64(first) {
		t.Fatalf("EpochFloor = %d, %v, expected %d", floor, err, first)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if copied, err := a.BackupTo(ctx, snapshot, 0); err != nil || !copied {
		t.Fatalf("BackupTo = %v, %v", copied, err)
	}
	madeSession(t, st)
	if err := os.Chmod(snapshot, 0o640); err != nil {
		t.Fatal(err)
	}
	for _, instance := range []string{"second", "third"} {
		if _, err := st.Epochs().BeginEpoch(ctx, instance); err != nil {
			t.Fatal(err)
		}
	}
	high, err := a.EpochFloor(ctx)
	if err != nil || high <= int64(first) {
		t.Fatalf("EpochFloor after two more epochs = %d, %v", high, err)
	}
	ran := 0
	restored, err := a.RestoreFrom(ctx, snapshot, func() error {
		ran++
		return nil
	})
	if err != nil || !restored || ran != 1 {
		t.Fatalf("RestoreFrom = %v, %v, callback runs = %d", restored, err, ran)
	}
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.PathSeparator == '/' && info.Mode().Perm() != 0o640 {
		t.Fatalf("restored file mode = %v, want 0640", info.Mode().Perm())
	}
	if floor, err := a.EpochFloor(ctx); err != nil || floor < high {
		t.Fatalf("EpochFloor regressed from %d to %d, %v", high, floor, err)
	}
	if n, err := a.SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("restored store contains %d sessions, %v", n, err)
	}
	kept, err := sequences(ctx, snapshot)
	if err != nil || kept["runtime_epochs"] != int64(first) {
		t.Fatalf("snapshot sequences modified: %+v, %v", kept, err)
	}
	refused, err := a.RestoreFrom(ctx, snapshot, func() error { return errors.New("pre-restore failed") })
	if refused || err == nil || !strings.Contains(err.Error(), "pre-restore failed") {
		t.Fatalf("RestoreFrom with failing callback = %v, %v", refused, err)
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	notADatabase(t, bad)
	if restored, err := a.RestoreFrom(ctx, bad, nil); restored || !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("RestoreFrom non-database = %v, %v", restored, err)
	}
}

// Non-database files fail LedgerTable and SessionRows with ErrCorrupt and report false for LedgerRows. Missing files report false for LedgerRows.
func TestLedgerProbesOfFilesThatAreNoStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	notADatabase(t, path)
	a := st.Admin()
	if _, err := a.LedgerTable(ctx, path); !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("non-database LedgerTable = %v", err)
	}
	if rows, err := a.LedgerRows(ctx, path); err != nil || rows {
		t.Fatalf("non-database LedgerRows = %v, %v", rows, err)
	}
	if rows, err := a.LedgerRows(ctx, filepath.Join(t.TempDir(), "missing.db")); err != nil || rows {
		t.Fatalf("missing file LedgerRows = %v, %v", rows, err)
	}
	if _, err := a.SessionRows(ctx); !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("non-database SessionRows = %v", err)
	}
}

// External schema probes distinguish databases with or without admissions/worker_executions and sessions/messages tables.
func TestLedgerProbesAndRowCountsOfOtherFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	made := func(path string, statements ...string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		uri, err := sqlitex.URI(path, "")
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, statement := range statements {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s on %s failed: %v", statement, path, err)
			}
		}
	}
	dir := t.TempDir()
	plain, admitted, executed := filepath.Join(dir, "plain.db"), filepath.Join(dir, "admitted.db"), filepath.Join(dir, "executed.db")
	made(plain, `CREATE TABLE notes (x TEXT)`)
	made(admitted, `CREATE TABLE admissions (id TEXT)`, `CREATE TABLE worker_executions (id TEXT)`, `INSERT INTO admissions VALUES ('a')`)
	made(executed, `CREATE TABLE admissions (id TEXT)`, `CREATE TABLE worker_executions (id TEXT)`,
		`INSERT INTO worker_executions VALUES ('w')`)
	st, _ := openTestStore(t, t.TempDir())
	a := st.Admin()
	for path, want := range map[string]bool{plain: false, admitted: true, executed: true} {
		if rows, err := a.LedgerRows(ctx, path); err != nil || rows != want {
			t.Fatalf("LedgerRows(%s) = %v, %v, want %v", filepath.Base(path), rows, err, want)
		}
	}
	if present, err := a.LedgerTable(ctx, plain); err != nil || present {
		t.Fatalf("LedgerTable without table = %v, %v", present, err)
	}
	if present, err := a.LedgerTable(ctx, admitted); err != nil || !present {
		t.Fatalf("LedgerTable with table = %v, %v", present, err)
	}
	for _, build := range []func(path string){
		func(path string) { made(path, `CREATE TABLE notes (x TEXT)`) },
		func(path string) { notADatabase(t, path) },
	} {
		other, _ := openTestStore(t, t.TempDir())
		path, err := other.file()
		if err != nil {
			t.Fatal(err)
		}
		build(path)
		t.Cleanup(func() { unlatch(path) })
		if rows, messages, ok := other.Admin().RowCounts(ctx); ok {
			t.Fatalf("RowCounts without full schema = %d, %d, %v", rows, messages, ok)
		}
	}
}

// RebuildDeferral returns detached status and deferral metadata when recorded, and false/nil for missing or unconfigured files.
func TestRebuildDeferralReadsTheRecord(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, path := quietStore(t)
	if detached, record, err := RebuildDeferral(ctx, path); err != nil || detached || record != nil {
		t.Fatalf("clean RebuildDeferral = %v, %+v, %v", detached, record, err)
	}
	rawRun(t, path, `INSERT INTO state_meta (key, value) VALUES ('`+staleKey+`', '1'), ('`+deferralKey+`', `+
		`'{"attempts":4,"futile":true,"holder_pids":[12,34],"holders_attempts":3}')`)
	detached, record, err := RebuildDeferral(ctx, path)
	if err != nil || !detached || record == nil {
		t.Fatalf("waiting RebuildDeferral = %v, %+v, %v", detached, record, err)
	}
	if record.Attempts != 4 || !record.Futile || !slices.Equal(record.Holders, []int{12, 34}) || record.HoldersAttempts != 3 {
		t.Fatalf("unexpected Deferral record = %+v", record)
	}
	if detached, record, err := RebuildDeferral(ctx, filepath.Join(t.TempDir(), "missing.db")); err != nil || detached || record != nil {
		t.Fatalf("missing file RebuildDeferral = %v, %+v, %v", detached, record, err)
	}
}
