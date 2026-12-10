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

	"github.com/nickheyer/icebath/v2/internal/launch"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// quietStore opens a store in a folder of its own with one session and three messages, then closes it, so nothing in the process holds
// the file. It returns the store and the database file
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
			fmt.Sprintf("quiet message %d", i), float64(i+1), fmt.Sprintf("quiet-uid-%d", i))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	return st, path
}

// notADatabase writes bytes that are no database at path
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

// writeRefused reports whether a connection of its own that waits for nobody is refused a write lock on the database at path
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

// The store declares the Admin capability, and on a file nothing holds every probe answers quiet and sound: no holder, no refusal, no
// live writer, no removed log, a clean open, no structural damage, an ok quick check, the journal mode, a passing write check, the row
// counts, a change stamp, the ledger table without rows, and the read counts of the readers while the store had the file open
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
		t.Fatalf("the readers of the open file are missing from %+v", ReadPools())
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	if !st.Capabilities().Admin {
		t.Fatal("the store does not declare the Admin capability")
	}
	a := st.Admin()
	if held := a.ForeignHolders(); len(held) != 0 {
		t.Fatalf("a quiet file has the holders %+v", held)
	}
	if err := a.HeldRefusal("Testing", false); err != nil {
		t.Fatalf("a quiet file is refused: %v", err)
	}
	if a.LiveWriter(ctx) {
		t.Fatal("a quiet file has a live writer")
	}
	if retired := a.DeletedSidecars(); len(retired) != 0 {
		t.Fatalf("a quiet file has holders of a removed log: %+v", retired)
	}
	count, counted := a.HolderCount()
	if want, wantCounted := sqlitex.CountHolders(path); count != want || counted != wantCounted {
		t.Fatalf("the holder count is %d, %v, and the scan counts %d, %v", count, counted, want, wantCounted)
	}
	if verdict := a.OpensCleanly(ctx); !verdict.Healthy() {
		t.Fatalf("a sound file does not open cleanly: %+v", verdict)
	}
	if a.StructuralDamage(ctx) {
		t.Fatal("a sound file has structural damage")
	}
	if got := a.IntegrityCheck(ctx, 0); got != sessions.IntegrityOK {
		t.Fatalf("the quick check of a sound file answers %q", got)
	}
	if got := a.IntegrityCheck(ctx, time.Minute); got != sessions.IntegrityOK {
		t.Fatalf("the quick check of a sound file with a deadline answers %q", got)
	}
	if mode, ok := a.JournalMode(ctx); !ok || mode != sqliteconfig.WAL {
		t.Fatalf("the journal mode reads %q, %v", mode, ok)
	}
	if verdict, err := a.WriteHealth(ctx, false); err != nil || !verdict.Healthy() {
		t.Fatalf("the write check of a quiet sound file answers %+v, %v", verdict, err)
	}
	if n, err := a.SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("the session rows are %d, %v", n, err)
	}
	if rows, messages, ok := a.RowCounts(ctx); !ok || rows != 1 || messages != int64(rawCount(t, path, `SELECT COUNT(*) FROM messages`)) {
		t.Fatalf("the row counts are %d, %d, %v", rows, messages, ok)
	}
	stamp, ok := a.ChangeStamp()
	if want, _ := changeStamp(path); !ok || stamp != want || stamp == 0 {
		t.Fatalf("the change stamp is %d, %v", stamp, ok)
	}
	if present, err := a.LedgerTable(ctx, path); err != nil || !present {
		t.Fatalf("the ledger table reads %v, %v", present, err)
	}
	if rows, err := a.LedgerRows(ctx, path); err != nil || rows {
		t.Fatalf("the ledger rows read %v, %v", rows, err)
	}
}

// A file that is not there yet answers absent from the quick check, a zero epoch floor, unknown row counts and stamp, an emergency copy
// with a message and no path, and a diagnosis that ran nothing else, and none of them makes the file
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
		t.Fatalf("the quick check of a missing file answers %q", got)
	}
	if floor, err := a.EpochFloor(ctx); err != nil || floor != 0 {
		t.Fatalf("the epoch floor of a missing file is %d, %v", floor, err)
	}
	if _, _, ok := a.RowCounts(ctx); ok {
		t.Fatal("a missing file has row counts")
	}
	if _, ok := a.ChangeStamp(); ok {
		t.Fatal("a missing file has a change stamp")
	}
	if snapshot, err := a.Preflight(ctx); err != nil || snapshot.Path != "" || snapshot.Message == "" {
		t.Fatalf("the emergency copy of a missing file is %+v, %v", snapshot, err)
	}
	diagnosis, err := a.Diagnose(ctx, &sessionsv1.DiagnoseRequest{DeadlineSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	if diagnosis.GetQuickCheck() != sessions.IntegrityAbsent || diagnosis.GetJournalMode() != "" || diagnosis.GetWriteHealthy() ||
		diagnosis.GetChangeStampKnown() {
		t.Fatalf("the diagnosis of a missing file is %+v", diagnosis)
	}
	if fsx.Lexists(path) {
		t.Fatalf("the admin verbs made %s", path)
	}
}

// doctorStaleSegment puts a row at the next free segment number into the word index's tables of the database at path, which makes every
// new message fail while reads pass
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

// Each kind of damage answers the admin probes as the doctor reads them: damage confined to the search index fails the clean open and is
// not structural, and a torn table fails the clean open, is structural and is the first problem the quick check names, with or without a
// deadline. A file nothing damaged passes every probe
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
			t.Errorf("%s opens cleanly as %+v", c.name, verdict)
		}
		if got := a.StructuralDamage(ctx); got != c.structural {
			t.Errorf("%s reads as structural damage %v", c.name, got)
		}
		for _, deadline := range []time.Duration{0, time.Minute} {
			check := a.IntegrityCheck(ctx, deadline)
			switch {
			case strings.HasPrefix(check, sessions.IntegrityIncomplete), strings.HasPrefix(check, sessions.IntegrityFailed),
				c.damage == nil && check != sessions.IntegrityOK, c.structural && check == sessions.IntegrityOK:
				t.Errorf("the quick check of %s with the deadline %s answers %q", c.name, deadline, check)
			}
		}
	}
}

// A quick check that runs past its deadline answers incomplete with the deadline in seconds
func TestIntegrityCheckStopsAtItsDeadline(t *testing.T) {
	t.Parallel()
	st, _ := quietStore(t)
	got := st.Admin().IntegrityCheck(t.Context(), time.Nanosecond)
	if !strings.HasPrefix(got, sessions.IntegrityIncomplete+": exceeded ") || !strings.HasSuffix(got, "s") {
		t.Fatalf("a quick check past its deadline answers %q", got)
	}
}

// The diagnosis of a quiet sound file fills every field: no holder of a removed log, an ok quick check, the journal mode, a passing write
// check, no structural damage and the change stamp, which its checks leave where it was, because they write nothing. A profile that does
// not exist is refused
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
		t.Errorf("the checks of the diagnosis moved the change stamp from %d to %d", before, stamp)
	}
	if len(diagnosis.GetDeletedSidecars()) != 0 || diagnosis.GetQuickCheck() != sessions.IntegrityOK ||
		diagnosis.GetJournalMode() != sqliteconfig.WAL || !diagnosis.GetWriteHealthy() || diagnosis.GetWriteUnavailable() ||
		diagnosis.GetWriteHealth() != "" || diagnosis.GetStructuralDamage() || !diagnosis.GetChangeStampKnown() ||
		diagnosis.GetChangeStamp() != stamp || len(diagnosis.GetHolders()) != 0 {
		t.Fatalf("the diagnosis of a quiet sound file is %+v", diagnosis)
	}
	if _, err := a.Diagnose(ctx, &sessionsv1.DiagnoseRequest{Profile: "nobody-has-this-profile"}); err == nil {
		t.Fatal("a diagnosis for a profile that does not exist ran")
	}
}

// The change stamp is the newer time of the database and of a write-ahead log that holds a frame. A log no longer than its header, such
// as the empty log a connection that can't write leaves behind, never moves it, a log with frames counts also without the database, and
// a file that is not there, or that left only an empty log, has none
func TestChangeStampCountsOnlyALogWithFrames(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	wal := path + "-wal"
	if _, ok := changeStamp(path); ok {
		t.Fatal("a missing file has a change stamp")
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
			t.Fatalf("%s the change stamp is %d, %v, want %d", when, stamp, ok, want.UnixNano())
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
	reads("with a newer log that holds a frame", framed)
	newer := written.Add(3 * time.Hour)
	stamped(path, newer, 4096)
	reads("with a database newer than its log", newer)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reads("with a log that holds a frame and no database", framed)
	stamped(wal, framed, 0)
	if stamp, ok := changeStamp(path); ok {
		t.Fatalf("an empty log without a database has the change stamp %d", stamp)
	}
}

// The journal mode switches to delete and back to wal on a file nothing holds, a file already in the mode answers that mode twice, a
// mode that is neither is refused as permanent, and a file that is not a database is refused before anything opens it
func TestSetJournalModeSwitchesAQuietFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := quietStore(t)
	a := st.Admin()
	if before, after, err := a.SetJournalMode(ctx, "DELETE", false); err != nil || before != sqliteconfig.WAL || after != sqliteconfig.Delete {
		t.Fatalf("the switch to delete answered %q, %q, %v", before, after, err)
	}
	if mode, known, err := headerJournal(path); err != nil || !known || mode != sqliteconfig.Delete {
		t.Fatalf("the header reads %q, %v, %v after the switch to delete", mode, known, err)
	}
	if mode, ok := a.JournalMode(ctx); !ok || mode != sqliteconfig.Delete {
		t.Fatalf("the journal mode reads %q, %v after the switch to delete", mode, ok)
	}
	if before, after, err := a.SetJournalMode(ctx, "delete", false); err != nil || before != sqliteconfig.Delete || after != before {
		t.Fatalf("the switch to the mode the file has answered %q, %q, %v", before, after, err)
	}
	if _, _, err := a.SetJournalMode(ctx, "memory", false); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a mode that is neither delete nor wal answered %v", err)
	}
	if before, after, err := a.SetJournalMode(ctx, "wal", false); err != nil && !strings.Contains(err.Error(), "virtual machine") {
		t.Fatalf("the switch back to wal answered %v", err)
	} else if err == nil && (before != sqliteconfig.Delete || after != sqliteconfig.WAL) {
		t.Fatalf("the switch back to wal answered %q, %q", before, after)
	}

	other, _ := openTestStore(t, t.TempDir())
	damaged, err := other.file()
	if err != nil {
		t.Fatal(err)
	}
	notADatabase(t, damaged)
	if _, _, err := other.Admin().SetJournalMode(ctx, "wal", false); !errors.Is(err, fault.ErrPermanent) ||
		!strings.Contains(err.Error(), "not a session database") {
		t.Fatalf("a file that is not a database answered %v", err)
	}
}

// The WAL reset bug is in every SQLite from 3.7.0 through 3.51.2 except the fixed 3.44.6 and 3.50.7 lines, and a version that does not
// read counts as one with the bug
func TestResetBugVersions(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]bool{
		"3.6.23": false, "3.7.0": true, "3.44.5": true, "3.44.6": false, "3.44.9": false, "3.45.0": true, "3.50.6": true, "3.50.7": false,
		"3.51.0": true, "3.51.2": true, "3.51.3": false, "3.53.4": false, "4.0": false, "": true, "3": true, "3.x.1": true, "3.1.2.3": true,
	} {
		if got := resetBug(version); got != want {
			t.Errorf("resetBug(%q) = %v, and the rule says %v", version, got, want)
		}
	}
	if resetBug(sqliteVersion(t.Context())) {
		t.Fatalf("the SQLite of this build, %s, has the WAL reset bug", sqliteVersion(t.Context()))
	}
}

// doctorLeftFrames leaves committed frames in the write-ahead log of the database at path with no connection open: rows go in on a
// connection that never copies its log back, the database and its log are saved while it is open and put back once it closed, and the
// shared memory goes, so the next opener reads the frames from the log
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

// The guard keeps every other writer out of the file until its release, which runs once however often it is called, and its passive
// checkpoint copies the frames a log kept into the database on its own connection while it holds the file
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
		t.Fatal("another connection took a write lock while the guard held the file")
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
		t.Fatalf("the database is %d bytes after the checkpoint and was %d, so the frames of the log stayed there", after.Size(), before.Size())
	}
	release()
	release()
	if writeRefused(t, path) {
		t.Fatal("another connection was refused a write lock after the guard let the file go")
	}
	if n, err := st.Admin().SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("the store reads %d, %v after the guard", n, err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("the database holds %d rows of the log after the checkpoint, and the log held 50", n)
	}
}

// Another connection with the file open keeps the guard from it: the refusal is contention with SQLite's busy answer in its chain, no
// release comes back, and the store works again once the other connection let the file go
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
		t.Fatalf("the guard of a held file answered %v, %v", guard, err)
	}
	if _, ok := errors.AsType[*sqlitex.Contended](err); !ok {
		t.Fatalf("the refusal %v lost the busy answer it chains", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if n, err := st.Admin().SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("the store reads %d, %v after the refused guard", n, err)
	}
}

// The integrity check runs under an armed startup watchdog, whose progress lease it takes and renews while it runs, and it ends the
// renewals before it answers
func TestIntegrityCheckUnderAWatchdog(t *testing.T) {
	t.Parallel()
	_, path := quietStore(t)
	watchdog := launch.NewStartup()
	ctx := launch.WithStartup(t.Context(), watchdog)
	watchdog.Arm(time.Hour)
	defer watchdog.Disarm()
	if got := integrityCheck(ctx, path, time.Minute); got != sessions.IntegrityOK {
		t.Fatalf("the quick check under a watchdog answers %q", got)
	}
	stop := leaseWhile(ctx, integrityPhase, integrityLease)
	stop()
	stop()
}

// The epoch floor of a file without epochs is 0, an empty file too, and a file whose epochs can't be read refuses the restore with its
// failure's kind and the way to the rescue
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
		t.Fatalf("the epoch floor of an empty file is %d, %v", floor, err)
	}
	notADatabase(t, path)
	floor, err := a.EpochFloor(ctx)
	if err == nil || !errors.Is(err, fault.ErrCorrupt) || !strings.Contains(err.Error(), "Rescue in /storage") {
		t.Fatalf("the epoch floor of a file that is not a database is %d, %v", floor, err)
	}
}

// An archived copy is checked with no store behind it: a whole copy passes the full check and the cheap probe above the limit, and a
// missing file, a file too small for a header, a file with no header and a file with a header and nothing readable fail, each with its
// size when it has one
func TestVerifyFileChecksAnArchivedCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := quietStore(t)
	a := st.Admin()
	dir := t.TempDir()
	copied := filepath.Join(dir, "copy.db")
	if ok, err := a.BackupTo(ctx, copied, 0); err != nil || !ok {
		t.Fatalf("the copy answered %v, %v", ok, err)
	}
	info, err := os.Stat(copied)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{0, 1} {
		if got := a.VerifyFile(ctx, copied, limit); !got.Valid || !got.Sized || got.Size != info.Size() || got.Message == "" {
			t.Fatalf("the whole copy with the limit %d is %+v", limit, got)
		}
	}
	if got := a.VerifyFile(ctx, filepath.Join(dir, "missing.db"), 0); got.Valid || got.Sized || got.Message == "" {
		t.Fatalf("a missing file is %+v", got)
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

// An emergency copy takes its name only once whole and checked, and the two newest copies stay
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
			t.Fatalf("the emergency copy is %+v", snapshot)
		}
		if got := rawCount(t, snapshot.Path, `SELECT COUNT(*) FROM sessions`); got != 1 {
			t.Fatalf("the emergency copy holds %d sessions", got)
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
		t.Fatalf("%d emergency copies and %d staging copies are left", kept, staged)
	}
}

// The epoch floor is the highest epoch the file handed out. A restore of an older snapshot puts its sessions back, runs the step before
// it once, keeps the epoch numbers from going back, gives the store the snapshot's permissions and leaves the snapshot as it was
// (upstream _backup.py _restore_epoch_source and _restore_db_pages chmod the restored file to the snapshot's mode)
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
		t.Fatalf("the epoch floor is %d, %v, and the epoch begun is %d", floor, err, first)
	}
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	if copied, err := a.BackupTo(ctx, snapshot, 0); err != nil || !copied {
		t.Fatalf("the copy answered %v, %v", copied, err)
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
		t.Fatalf("the epoch floor is %d, %v after two more epochs", high, err)
	}
	ran := 0
	restored, err := a.RestoreFrom(ctx, snapshot, func() error {
		ran++
		return nil
	})
	if err != nil || !restored || ran != 1 {
		t.Fatalf("the restore answered %v, %v with the step before it run %d times", restored, err, ran)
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
		t.Fatalf("the restored store is %v, and the snapshot 0640", info.Mode().Perm())
	}
	if floor, err := a.EpochFloor(ctx); err != nil || floor < high {
		t.Fatalf("the epoch floor went from %d to %d, %v", high, floor, err)
	}
	if n, err := a.SessionRows(ctx); err != nil || n != 1 {
		t.Fatalf("the restored store holds %d sessions, %v", n, err)
	}
	kept, err := sequences(ctx, snapshot)
	if err != nil || kept["runtime_epochs"] != int64(first) {
		t.Fatalf("the snapshot changed: %+v, %v", kept, err)
	}
	refused, err := a.RestoreFrom(ctx, snapshot, func() error { return errors.New("the step before failed") })
	if refused || err == nil || !strings.Contains(err.Error(), "the step before failed") {
		t.Fatalf("a restore whose step before failed answered %v, %v", refused, err)
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	notADatabase(t, bad)
	if restored, err := a.RestoreFrom(ctx, bad, nil); restored || !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a snapshot that is not a database answered %v, %v", restored, err)
	}
}

// A file that is not a database fails the ledger table read and the session count with the corruption kind, has no ledger rows, and
// answers its file as not there in the ledger rows of a path that does not exist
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
		t.Fatalf("the ledger table of a file that is not a database answered %v", err)
	}
	if rows, err := a.LedgerRows(ctx, path); err != nil || rows {
		t.Fatalf("the ledger rows of a file that is not a database answered %v, %v", rows, err)
	}
	if rows, err := a.LedgerRows(ctx, filepath.Join(t.TempDir(), "missing.db")); err != nil || rows {
		t.Fatalf("the ledger rows of a missing file answered %v, %v", rows, err)
	}
	if _, err := a.SessionRows(ctx); !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("the session count of a file that is not a database answered %v", err)
	}
}

// The ledger probes and the row counts of files no store of this build made: a row in the admission ledger or in the worker executions
// is a ledger row, a database without the ledger tables has none and no ledger table, and a store file without the tables of sessions
// and messages, or that holds no database, has no row counts, which never means zero rows (upstream test_has_runtime_ledger_rows_matches,
// test_has_runtime_ledger_table_answers_the_downgrade_guard_snapshot_probe, test_session_row_counts_match)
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
			t.Fatalf("the ledger rows of %s read %v, %v; want %v", filepath.Base(path), rows, err, want)
		}
	}
	if present, err := a.LedgerTable(ctx, plain); err != nil || present {
		t.Fatalf("the ledger table of a database without one reads %v, %v", present, err)
	}
	if present, err := a.LedgerTable(ctx, admitted); err != nil || !present {
		t.Fatalf("the ledger table of a database with one reads %v, %v", present, err)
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
			t.Fatalf("a store file without sessions counts %d sessions and %d messages", rows, messages)
		}
	}
}

// The deferral record of a waiting rebuild reads back with its counts, holders and futility, beside the mark of detached indexes, and a
// file without either has none
func TestRebuildDeferralReadsTheRecord(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, path := quietStore(t)
	if detached, record, err := RebuildDeferral(ctx, path); err != nil || detached || record != nil {
		t.Fatalf("a file without a waiting rebuild answered %v, %+v, %v", detached, record, err)
	}
	rawRun(t, path, `INSERT INTO state_meta (key, value) VALUES ('`+staleKey+`', '1'), ('`+deferralKey+`', `+
		`'{"attempts":4,"futile":true,"holder_pids":[12,34],"holders_attempts":3}')`)
	detached, record, err := RebuildDeferral(ctx, path)
	if err != nil || !detached || record == nil {
		t.Fatalf("a waiting rebuild answered %v, %+v, %v", detached, record, err)
	}
	if record.Attempts != 4 || !record.Futile || !slices.Equal(record.Holders, []int{12, 34}) || record.HoldersAttempts != 3 {
		t.Fatalf("the deferral record reads %+v", record)
	}
	if detached, record, err := RebuildDeferral(ctx, filepath.Join(t.TempDir(), "missing.db")); err != nil || detached || record != nil {
		t.Fatalf("a missing file answered %v, %+v, %v", detached, record, err)
	}
}
