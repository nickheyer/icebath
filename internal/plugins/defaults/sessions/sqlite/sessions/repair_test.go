package sessions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// repairFixture creates a closed test database with one session and ten messages, returning store, path, and session ID.
func repairFixture(t *testing.T) (*store, string, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	id := madeSession(t, st)
	exec := storeExec(t, st)
	for i := range 10 {
		exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', ?, ?, ?)`, id,
			fmt.Sprintf("quick brown fox %d", i), float64(i+1), fmt.Sprintf("repair-uid-%02d", i))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	return st, path, id
}

// rawRun executes statements against path using a fresh connection with registered functions.
func rawRun(t *testing.T, path string, statements ...string) {
	t.Helper()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, statement := range statements {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// repairExecErr executes statement against path with registered functions and returns any SQLite error.
func repairExecErr(t *testing.T, path, statement string) error {
	t.Helper()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.ExecContext(t.Context(), statement)
	return err
}

// repairCookie reads schema_version on a repair connection with writable_schema enabled.
func repairCookie(t *testing.T, path string) int64 {
	t.Helper()
	conn, done, err := repairConn(t.Context(), path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var version int64
	if _, err := conn.ExecContext(t.Context(), "PRAGMA writable_schema=ON"); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), "PRAGMA schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "PRAGMA writable_schema=OFF"); err != nil {
		t.Fatal(err)
	}
	return version
}

// rawCount executes an integer COUNT query on a standalone connection to path.
func rawCount(t *testing.T, path, query string, args ...any) int {
	t.Helper()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// fileSum returns the SHA-256 digest of path.
func fileSum(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// identityOf returns the OS file identity of path or fails the test.
func identityOf(t *testing.T, path string) sqlitex.Identity {
	t.Helper()
	id, ok := sqlitex.IdentityAt(path)
	if !ok {
		t.Fatalf("failed to stat identity of %s", path)
	}
	return id
}

// doubleSearchEntry duplicates the sqlite_master row for messages_fts to induce schema corruption.
func doubleSearchEntry(t *testing.T, path string) {
	t.Helper()
	rawRun(t, path, "PRAGMA writable_schema=ON", `INSERT INTO sqlite_master (type, name, tbl_name, rootpage, sql) SELECT type, name, tbl_name, `+
		`rootpage, sql FROM sqlite_master WHERE name = 'messages_fts'`)
}

// staleTreeIndex empties an index B-tree while leaving its full definition intact so integrity_check flags mismatched counts.
func staleTreeIndex(t *testing.T, path, index string) {
	t.Helper()
	var definition string
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`, index).Scan(&definition)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	quoted := strings.ReplaceAll(definition, "'", "''")
	rawRun(t, path, "PRAGMA writable_schema=ON", `UPDATE sqlite_master SET sql = '`+quoted+` WHERE 0' WHERE type = 'index' AND name = '`+index+`'`)
	rawRun(t, path, "REINDEX "+index)
	rawRun(t, path, "PRAGMA writable_schema=ON", `UPDATE sqlite_master SET sql = '`+quoted+`' WHERE type = 'index' AND name = '`+index+`'`)
}

// smashSessions zeroes/overwrites the sessions table root page to induce unrepairable table-page corruption.
func smashSessions(t *testing.T, path string) {
	t.Helper()
	var root, size int64
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRowContext(t.Context(), `SELECT rootpage FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`).Scan(&root)
	if err == nil {
		err = db.QueryRowContext(t.Context(), "PRAGMA page_size").Scan(&size)
	}
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (root-1)*size); err != nil {
		t.Fatal(err)
	}
}

// Duplicate catalog entries cause statements to fail with schema malformed; surgery backs up the DB,
// removes the duplicate via dedup_schema, promotes in place, and bumps schema_version.
func TestRepairHealsADoubledCatalogEntry(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	doubleSearchEntry(t, path)
	if err := repairExecErr(t, path, "PRAGMA journal_mode"); !schemaMalformed(err) {
		t.Fatalf("PRAGMA journal_mode on duplicate catalog returned %v, want schema malformed", err)
	}
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || verdict.Unavailable || !strings.Contains(verdict.Reason, "malformed") {
		t.Fatalf("opensCleanly on duplicate catalog = %+v", verdict)
	}
	cookie := repairCookie(t, path)
	before := identityOf(t, path)
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "dedup_schema" || repaired.Failure != "" {
		t.Fatalf("surgery = %+v", repaired)
	}
	if repaired.Backup == "" || !fsx.IsFile(repaired.Backup) || !strings.HasPrefix(filepath.Base(repaired.Backup), filepath.Base(path)+backupInfix) {
		t.Fatalf("missing forensic backup: %q", repaired.Backup)
	}
	if identityOf(t, path) != before {
		t.Fatal("surgery replaced the database inode instead of promoting pages in place")
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("post-repair opensCleanly = %+v", got)
	}
	if got := repairCookie(t, path); got == cookie {
		t.Fatalf("schema_version stayed at %d after repair", got)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 10 {
		t.Fatalf("FTS match count = %d after repair, want 10", n)
	}
	if fsx.Lexists(path + ".repair-scratch") {
		t.Fatal("repair scratch file left on disk")
	}
	if fsx.Lexists(path + attemptsSuffix) {
		t.Fatal("repaired file retained attempt ledger")
	}
}

// Stale index B-trees are detected by opensCleanly and repaired with reindex_btree while preserving WAL mode.
func TestRepairRebuildsAStaleIndex(t *testing.T) {
	t.Parallel()
	st, path, id := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || !strings.Contains(verdict.Reason, "wrong # of entries in index idx_messages_session") {
		t.Fatalf("opensCleanly on stale index = %+v", verdict)
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "reindex_btree" || repaired.Backup != "" {
		t.Fatalf("surgery = %+v", repaired)
	}
	if backups := malformedBackups(path); len(backups) != 0 {
		t.Fatalf("backup=false still created backups: %v", backups)
	}
	if repaired.JournalBefore != sqliteconfig.WAL || headerMode(path) != sqliteconfig.WAL {
		t.Fatalf("journal mode transitioned from %q to %q", repaired.JournalBefore, headerMode(path))
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("post-repair opensCleanly = %+v", got)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages INDEXED BY idx_messages_session WHERE session_id = ?`, id); n != 10 {
		t.Fatalf("indexed message count = %d, want 10", n)
	}
}

// A stale segment row in FTS shadow _idx tables breaks new inserts while reads and integrity_check pass;
// writeProbe catches the constraint error and rebuild_fts fixes all three search indexes.
func TestWriteProbeFindsAStaleSegmentAndTheRepairHealsIt(t *testing.T) {
	t.Parallel()
	for _, table := range searchTables {
		t.Run(table, func(t *testing.T) {
			st, path, id := repairFixture(t)
			used := map[int]bool{}
			for segment := range rawCount(t, path, `SELECT COALESCE(MAX(segid), 0) FROM `+table+`_idx`) + 1 {
				used[segment] = rawCount(t, path, `SELECT COUNT(*) FROM `+table+`_idx WHERE segid = ?`, segment) > 0
			}
			stale := 1
			for used[stale] {
				stale++
			}
			rawRun(t, path, fmt.Sprintf(`INSERT INTO %s_idx(segid, term, pgno) VALUES (%d, X'', 2)`, table, stale))
			appended := func(uid string) error {
				return repairExecErr(t, path, fmt.Sprintf(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) `+
					`VALUES ('%s', 'user', 'zebra yak xylophone wombat', 99, '%s')`, id, uid))
			}
			if err := appended("before"); err == nil || !strings.Contains(err.Error(), "constraint failed") {
				t.Fatalf("insert over stale %s segment returned %v, want constraint failed", table, err)
			}
			verdict := opensCleanly(t.Context(), path)
			if verdict.Healthy() || verdict.Unavailable || !strings.Contains(verdict.Reason, "constraint failed") {
				t.Fatalf("opensCleanly on stale %s segment = %+v", table, verdict)
			}
			if n := rawCount(t, path, `SELECT COUNT(*) FROM sessions`); n != 1 {
				t.Fatalf("probe leaked session rows: count=%d", n)
			}
			if structuralDamage(t.Context(), path) {
				t.Fatal("FTS-only damage misclassified as structural")
			}
			repaired, err := st.surgery(t.Context(), path, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if !repaired.Repaired || repaired.Strategy != "rebuild_fts" {
				t.Fatalf("surgery = %+v", repaired)
			}
			if got := opensCleanly(t.Context(), path); !got.Healthy() {
				t.Fatalf("post-repair opensCleanly = %+v", got)
			}
			if err := appended("after"); err != nil {
				t.Fatalf("insert after repair failed: %v", err)
			}
			if n := rawCount(t, path, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != 11 {
				t.Fatalf("message count after post-repair insert = %d, want 11", n)
			}
		})
	}
}

// Corrupt FTS block data causes FTS queries and writes to fail while base messages remain intact;
// opensCleanly detects it without reporting structural damage and rebuild_fts restores search and writes.
func TestRepairHealsADamagedSearchIndex(t *testing.T) {
	t.Parallel()
	st, path, id := repairFixture(t)
	rawRun(t, path, `UPDATE messages_fts_data SET block = X'DEADBEEFDEADBEEFDEADBEEFDEADBEEF'`)
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages`); n != 10 {
		t.Fatalf("messages count = %d, want 10", n)
	}
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || verdict.Unavailable {
		t.Fatalf("opensCleanly on corrupt FTS data = %+v", verdict)
	}
	if structuralDamage(t.Context(), path) {
		t.Fatal("FTS-only damage misclassified as structural")
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "rebuild_fts" {
		t.Fatalf("surgery = %+v", repaired)
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("post-repair opensCleanly = %+v", got)
	}
	if err := repairExecErr(t, path, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('`+id+
		`', 'user', 'quick brown fox after the repair', 99, 'after')`); err != nil {
		t.Fatalf("insert after repair failed: %v", err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 11 {
		t.Fatalf("FTS match count = %d after repair, want 11", n)
	}
}

// Unrepairable table-page corruption fails all strategies without altering bytes, reuses a single forensic backup,
// increments the attempt ledger, and blocks further automatic attempts once repairBudget is exhausted.
func TestFailedRepairLeavesTheFileAndSpendsTheBudget(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	smashSessions(t, path)
	if !structuralDamage(t.Context(), path) {
		t.Fatal("corrupt sessions root page was not classified as structural damage")
	}
	sum := fileSum(t, path)
	for run := 1; run <= repairBudget; run++ {
		repaired, err := st.surgery(t.Context(), path, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if repaired.Repaired || repaired.Failure == "" || repaired.Backup == "" {
			t.Fatalf("run %d surgery = %+v", run, repaired)
		}
		if fileSum(t, path) != sum {
			t.Fatalf("run %d modified damaged file", run)
		}
		if fsx.Lexists(path + ".repair-scratch") {
			t.Fatalf("run %d left scratch file on disk", run)
		}
		if ledger := readLedger(path); ledger.Failed != run || ledger.Fingerprint != st.fingerprint(path) {
			t.Fatalf("run %d ledger = %+v", run, ledger)
		}
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("failed runs created %d backups, want 1 deduplicated backup: %v", len(backups), backups)
	}
	if !st.budgetSpent(path) {
		t.Fatal("budgetSpent = false after repairBudget failures")
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "/storage rescue") ||
		!strings.Contains(repaired.Failure, filepath.Base(path)+attemptsSuffix) ||
		!strings.Contains(repaired.Failure, "Do not open the database with a sqlite3 shell") {
		t.Fatalf("post-budget surgery = %+v", repaired)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("post-budget run altered backups: %v", backups)
	}
}

// Active writer transactions reject repair with ErrContention before copying or spending budget.
func TestRepairRefusesWhileAnotherConnectionHoldsTheFile(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	repaired, err := st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) {
		t.Fatalf("contended surgery = %+v, %v", repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("refused repair created backup or recorded attempt")
	}
}

// Even an idle read connection keeps the file held against repair so backups or probes do not race potential writers.
func TestRepairRefusesWhileAReaderHasTheFileOpen(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxIdleConns(1)
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&n); err != nil || n != 10 {
		t.Fatalf("reader count = %d, %v", n, err)
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("surgery with open reader = %+v, %v", repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("refused repair created backup or recorded attempt")
	}
}

// Timing out waiting on the external repair lock returns ErrContention without creating backups or ledger entries.
func TestRepairStopsBehindTheRepairLock(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	release, held, _, err := fsx.LockRecorded(t.Context(), path+".repair.lock", 0)
	if err != nil || !held {
		t.Fatalf("failed to acquire repair lock: %v", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	repaired, err := st.surgery(ctx, path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("surgery with held lock = %+v, %v", repaired, err)
	}
	if len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("lock-contended repair created backup or recorded attempt")
	}
}

// Re-checking the attempt budget after acquiring the lock catches budget exhaustion caused by a concurrent predecessor.
func TestRepairReadsTheBudgetAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	sum := fileSum(t, path)
	release, held, _, err := fsx.LockRecorded(t.Context(), path+".repair.lock", 0)
	if err != nil || !held {
		t.Fatalf("failed to acquire repair lock: %v", err)
	}
	var repaired sessions.Repaired
	var refused error
	var wg sync.WaitGroup
	wg.Go(func() { repaired, refused = st.surgery(t.Context(), path, true, false) })
	for range repairBudget {
		st.recordRepair(path, false)
	}
	release()
	wg.Wait()
	if refused != nil || repaired.Repaired || repaired.Failure != spentText(path) || repaired.Backup != "" {
		t.Fatalf("surgery after predecessor spent budget = %+v, %v", repaired, refused)
	}
	if ledger := readLedger(path); ledger.Failed != repairBudget || fileSum(t, path) != sum || len(malformedBackups(path)) != 0 {
		t.Fatalf("budget-stopped repair altered attempts (%d), bytes, or backups", ledger.Failed)
	}
}

// Stale scratch files are unlinked before pre-repair probing, and already-healthy databases return without backup.
func TestRepairRemovesAStaleWorkingCopy(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	for _, name := range append([]string{path + ".repair-scratch"}, sqlitex.Journals(path+".repair-scratch")...) {
		if err := os.WriteFile(name, []byte("stale scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "already_healthy" || repaired.Backup != "" {
		t.Fatalf("surgery on healthy file = %+v", repaired)
	}
	for _, name := range append([]string{path + ".repair-scratch"}, sqlitex.Journals(path+".repair-scratch")...) {
		if fsx.Lexists(name) {
			t.Fatalf("stale scratch file %s remained", name)
		}
	}
}

// Maintain repair fixes the store's own database, reports the applied strategy, and clears latched corruption state.
func TestRepairTaskMendsTheStoreFile(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	latch(path, "test latch")
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) }
	check := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true}, progress)
	if check == nil || !strings.Contains(check.Error(), "does not open cleanly") {
		t.Fatalf("CheckOnly on corrupt DB = %v", check)
	}
	if err := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: true}, progress); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(said, "\n"), how("reindex_btree")) {
		t.Fatalf("progress output %q missing strategy summary", said)
	}
	if _, ok := latched(path); ok {
		t.Fatal("repair did not clear corruption latch")
	}
	err := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR}, progress)
	if _, ok := errors.AsType[*sessions.Unneeded](err); !ok {
		t.Fatalf("repair on healthy DB = %v, want *sessions.Unneeded", err)
	}
}

// fingerprint ignores mtime and SQLite commit counters while detecting real content/size changes,
// and refuses raw reads when another store holds path open.
func TestFingerprintFollowsTheBytesAlone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "damaged.db")
	data := bytes.Repeat([]byte("0123456789abcdef"), 3*fingerprintSample/16)
	copy(data, "SQLite format 3\x00")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	st := &store{}
	first := st.fingerprint(path)
	if !strings.HasPrefix(first, fmt.Sprintf("%d:", len(data))) || len(first) != len(fmt.Sprint(len(data)))+1+32 {
		t.Fatalf("unexpected fingerprint format: %q", first)
	}
	if err := os.Chtimes(path, time.Now(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != first {
		t.Fatal("mtime change altered fingerprint")
	}
	changed := bytes.Clone(data)
	changed[25], changed[93] = 'X', 'Y'
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != first {
		t.Fatal("volatile header counter change altered fingerprint")
	}
	changed[100] = 'Z'
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got == first {
		t.Fatal("payload change did not update fingerprint")
	}
	if err := os.WriteFile(path, data[:len(data)-100], 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got == first || !strings.HasPrefix(got, fmt.Sprintf("%d:", len(data)-100)) {
		t.Fatalf("truncated file fingerprint = %q", got)
	}
	holding := holdOpen(t, path)
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("fingerprint on held file = %q, want empty", got)
	}
	if kept, why := st.forensicBackup(path); kept != "" || !strings.Contains(why, "still has") {
		t.Fatalf("forensicBackup on held file = %q, %q", kept, why)
	}
	runtime.KeepAlive(holding)
}

// holdOpen registers another *store in this process as holding path open while kept reachable.
func holdOpen(t *testing.T, path string) *store {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	other := &store{db: db, path: path}
	other.holding(path)
	return other
}

// Attempt ledgers track failures per fingerprint, reset on file change, recover from corrupt JSON,
// continue counting under recorded fingerprint while held, avoid writing without a fingerprint, and clear on repair.
func TestRepairLedgerCountsFailuresOfOneForm(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "damaged.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	st := &store{}
	for range repairBudget - 1 {
		st.recordRepair(path, false)
	}
	if st.budgetSpent(path) {
		t.Fatal("budgetSpent = true before reaching repairBudget")
	}
	st.recordRepair(path, false)
	if !st.budgetSpent(path) {
		t.Fatal("budgetSpent = false at repairBudget")
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{2}, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if st.budgetSpent(path) {
		t.Fatal("modified file inherited previous spent budget")
	}
	st.recordRepair(path, false)
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("reset ledger count = %d, want 1", ledger.Failed)
	}
	if err := os.WriteFile(path+attemptsSuffix, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st.budgetSpent(path) {
		t.Fatal("corrupt ledger reported budget spent")
	}
	st.recordRepair(path, false)
	recorded := readLedger(path)
	if recorded.Failed != 1 || recorded.Fingerprint != st.fingerprint(path) {
		t.Fatalf("ledger after corrupt JSON = %+v", recorded)
	}
	holding := holdOpen(t, path)
	st.recordRepair(path, false)
	st.recordRepair(path, false)
	if ledger := readLedger(path); ledger.Failed != 3 || ledger.Fingerprint != recorded.Fingerprint {
		t.Fatalf("ledger while held = %+v", ledger)
	}
	if !st.budgetSpent(path) {
		t.Fatal("budgetSpent returned false while held at limit")
	}
	runtime.KeepAlive(holding)
	st.recordRepair(path, true)
	if fsx.Lexists(path + attemptsSuffix) {
		t.Fatal("repaired file retained attempt ledger")
	}
	other := filepath.Join(t.TempDir(), "held.db")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	held := holdOpen(t, other)
	st.recordRepair(other, false)
	if fsx.Lexists(other + attemptsSuffix) {
		t.Fatal("wrote ledger without any readable fingerprint")
	}
	runtime.KeepAlive(held)
}

// Forensic backups include sidecar journals, deduplicate byte-identical databases, cap retention at keptBackups,
// and clean up leftover staging debris.
func TestForensicBackupsAreDedupedAndCapped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	data := bytes.Repeat([]byte("damaged page "), 20000)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-journal", []byte("hot journal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-wal", []byte("log frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.db"+stagingInfix+"20000101_000000"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	st := &store{}
	first, why := st.forensicBackup(path)
	if first == "" {
		t.Fatal(why)
	}
	if got, _ := os.ReadFile(first + "-journal"); string(got) != "hot journal" {
		t.Fatalf("backup -journal = %q", got)
	}
	if got, _ := os.ReadFile(first + "-wal"); string(got) != "log frames" {
		t.Fatalf("backup -wal = %q", got)
	}
	if backups := malformedBackups(path); len(backups) != 1 || backups[0] != first {
		t.Fatalf("unexpected backup list: %v", backups)
	}
	if fsx.Lexists(filepath.Join(dir, "state.db"+stagingInfix+"20000101_000000")) {
		t.Fatal("stale staging debris remained")
	}
	// Identical bytes with a newer mtime still deduplicate against the latest backup.
	if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	again, _ := st.forensicBackup(path)
	if again != first {
		t.Fatalf("identical file created duplicate backup %s", again)
	}
	data[len(data)/2] = '!'
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if third, _ := st.forensicBackup(path); third == first || third == "" {
		t.Fatalf("interior mutation reused backup %s", third)
	}
	for i := range keptBackups + 1 {
		data[i] = 'a' + byte(i)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if kept, why := st.forensicBackup(path); kept == "" {
			t.Fatal(why)
		}
	}
	backups := malformedBackups(path)
	if len(backups) != keptBackups {
		t.Fatalf("retained %d backups: %v", len(backups), backups)
	}
	if fsx.Lexists(first) || fsx.Lexists(first+"-journal") || fsx.Lexists(first+"-wal") {
		t.Fatal("oldest backup or sidecar survived pruning cap")
	}
	for _, kept := range backups {
		if !fsx.IsFile(kept+"-journal") || !fsx.IsFile(kept+"-wal") {
			t.Fatalf("retained backup %s missing sidecars", kept)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), stagingInfix) {
			t.Fatalf("staging file %s remained", entry.Name())
		}
	}
}

// Disk space checks enforce backupFloor / 2% headroom and reserve 2x copy overhead for scratch compaction.
func TestRepairSpaceChecks(t *testing.T) {
	t.Parallel()
	if got := backupHeadroom(1 << 30); got != backupFloor {
		t.Fatalf("small-disk headroom = %d", got)
	}
	if got := backupHeadroom(100 << 30); got != 2<<30 {
		t.Fatalf("100 GiB headroom = %d", got)
	}
	path := filepath.Join(t.TempDir(), "state.db")
	if why := backupShort(path, 100, 1000, 900); why != "" {
		t.Fatalf("exact-fit backup refused: %s", why)
	}
	if why := backupShort(path, 101, 1000, 900); !strings.Contains(why, "only") {
		t.Fatalf("insufficient-space backup returned %q", why)
	}
	if why := scratchShort(path, 100, 1300, 1000); why != "" {
		t.Fatalf("exact-fit scratch refused: %s", why)
	}
	if why := scratchShort(path, 100, 1299, 1000); !strings.Contains(why, "compacting") {
		t.Fatalf("insufficient-space scratch returned %q", why)
	}
	if why := backupRoom(filepath.Join(t.TempDir(), "missing.db")); why == "" {
		t.Fatal("allowed backup when source size is unreadable")
	}
	// Bundle footprint includes the WAL file alongside the main database.
	counted := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(counted, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	walFile, err := os.Create(counted + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	err = walFile.Truncate(400 << 20)
	walFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	need, free, room, why := diskBudget(counted, "repair copy")
	if why != "" || need != 1000+400<<20 || free <= 0 || room < backupFloor {
		t.Fatalf("diskBudget = need=%d free=%d room=%d why=%q", need, free, room, why)
	}
}

// snapshotDeadline enforces repairWait as a minimum and scales proportionally above it with total DB + WAL footprint.
func TestSnapshotDeadlineScalesWithTheFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if got, err := snapshotDeadline(path); err != nil || got != repairWait {
		t.Fatalf("missing file deadline = %s: %v", got, err)
	}
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := snapshotDeadline(path); err != nil || got != repairWait {
		t.Fatalf("small file deadline = %s: %v", got, err)
	}
	for _, name := range []string{path, path + "-wal"} {
		f, err := os.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Truncate(2 << 30)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	want := time.Duration(float64(4<<30) / snapshotRate * float64(time.Second))
	if got, err := snapshotDeadline(path); err != nil || got != want {
		t.Fatalf("4 GiB deadline = %s, want %s: %v", got, want, err)
	}
}

// consumesAttempt is true only for corruption errors, whereas transient/environmental errors return Unavailable without consuming budget.
func TestRepairFailureKinds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		make               func(t *testing.T) (string, error)
		consumes, unprobed bool
	}{
		{"corrupt table", sqliteCorrupt, true, false},
		{"not a database", sqliteNotADatabase, true, false},
		{"busy lock", sqliteBusy, false, true},
		{"disk full", sqliteFull, false, true},
		{"cannot open", sqliteCantOpen, false, true},
		{"read-only", sqliteReadOnly, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, raised := c.make(t)
			t.Cleanup(func() { unlatch(path) })
			if got := consumesAttempt(raised); got != c.consumes {
				t.Errorf("consumesAttempt = %v", got)
			}
			if got := unprobed(raised); got != c.unprobed {
				t.Errorf("unprobed = %v", got)
			}
		})
	}
	if consumesAttempt(context.DeadlineExceeded) || !unprobed(context.Canceled) {
		t.Error("canceled/deadline errors misclassified as corruption")
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if verdict := opensCleanly(t.Context(), missing); !verdict.Unavailable {
		t.Fatalf("opensCleanly on missing file = %+v", verdict)
	}
	if fsx.Lexists(missing) {
		t.Fatal("probe created missing database file")
	}
}

// damageStructural returns true only for freelist corruption, non-FTS trees, or non-FTS missing index rows.
func TestDamageStructural(t *testing.T) {
	t.Parallel()
	roots := map[int64]string{2: "sessions", 7: "messages_fts_data", 9: "messages_fts_trigram_idx", 11: "archive_fts_data"}
	cases := []struct {
		line string
		want bool
	}{
		{"Freelist: size is 3 but should be 4", true},
		{"Tree 2 page 2 cell 0: invalid page number", true},
		{"Tree 7 page 7: btreeInitPage() returns error code 11", false},
		{"Tree 9 page 9 cell 1: 2nd reference to page 30", false},
		{"Tree 11 page 11: free space corruption", true},
		{"Tree 40 page 40: unknown tree", false},
		{"row 3 missing from index idx_messages_session", true},
		{"row 3 missing from index messages_fts_cjk_idx", false},
		{"wrong # of entries in index messages_fts_idx", false},
		{"unrelated output", false},
	}
	for _, c := range cases {
		if got := damageStructural([]string{c.line}, roots); got != c.want {
			t.Errorf("damageStructural(%q) = %v, want %v", c.line, got, c.want)
		}
	}
	if damageStructural(nil, roots) {
		t.Error("nil lines reported as structural damage")
	}
}

// unlinkTriple removes database and sidecars cleanly; claimRepair grants once per resolved path.
func TestRepairHousekeeping(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db.repair-scratch")
	for _, name := range append([]string{path}, sqlitex.Journals(path)[:2]...) {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if failed := unlinkTriple(path); failed != "" {
		t.Fatal(failed)
	}
	for _, name := range append([]string{path}, sqlitex.Journals(path)...) {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s remained after unlinkTriple: %v", name, err)
		}
	}
	claimed := filepath.Join(t.TempDir(), "claimed.db")
	if !claimRepair(claimed) || claimRepair(claimed) {
		t.Fatal("claimRepair did not grant exactly once for the same path")
	}
	if !claimRepair(filepath.Join(t.TempDir(), "other.db")) {
		t.Fatal("claimRepair blocked a distinct path")
	}
}

// writable auto-fixes read-only files inside icebath's own home directory and rejects external read-only files with chmod instructions.
func TestWritableMendsOnlyInsideTheSettingsFolder(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	inside := filepath.Join(home, "sessions.db")
	if err := os.WriteFile(inside, []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := writable(inside, home, false); err != nil {
		t.Fatal(err)
	}
	if access(inside) != nil {
		t.Fatal("file inside home remained read-only")
	}
	outside := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside+"-wal", []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	// Restore write bits so TempDir cleanup succeeds on strict filesystems.
	t.Cleanup(func() { os.Chmod(outside+"-wal", 0o600) })
	if err := writable(outside, home, true); err != nil {
		t.Fatalf("directoryOnly check inspected files: %v", err)
	}
	err := writable(outside, home, false)
	if access(outside+"-wal") == nil {
		// Root/privileged users can write 0400 files without permission errors.
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), "chmod u+rw") || !strings.Contains(err.Error(), "Do not delete the -wal file") ||
		!strings.Contains(err.Error(), outside+"-wal") {
		t.Fatalf("unexpected error for read-only external WAL: %v", err)
	}
	if err := writable(":memory:", home, false); err != nil {
		t.Fatal(err)
	}
}

// usable treats missing sidecars as non-blocking, and writable leaves already-writable permissions untouched.
func TestWritableLeavesWhatNeedsNoMending(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if !usable(filepath.Join(home, "gone.db-wal")) {
		t.Fatal("missing WAL file treated as unreadable")
	}
	healthy := filepath.Join(home, "healthy.db")
	if err := os.WriteFile(healthy, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(healthy+"-wal", []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	modes := map[string]fs.FileMode{}
	for _, name := range []string{home, healthy, healthy + "-wal"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		modes[name] = info.Mode()
	}
	if err := writable(healthy, home, false); err != nil {
		t.Fatal(err)
	}
	for name, was := range modes {
		if info, err := os.Stat(name); err != nil || info.Mode() != was {
			t.Fatalf("%s mode changed from %v (%v)", name, was, err)
		}
	}
}

// Attempt ledger serializes expected JSON keys and local timestamp format.
func TestRepairLedgerFormat(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	(&store{}).recordRepair(path, false)
	data, err := os.ReadFile(path + attemptsSuffix)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"fingerprint", "failed_attempts", "last_attempt"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("ledger missing %s: %s", key, data)
		}
	}
	if _, err := time.ParseInLocation("2006-01-02T15:04:05", fmt.Sprint(fields["last_attempt"]), time.Local); err != nil {
		t.Errorf("unparseable last_attempt %v", fields["last_attempt"])
	}
}

// rawSafe blocks raw reads while probe, exclusiveRepair, or trackRepair handles remain open.
func TestRawReadsWaitForRepairConnections(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	if st.fingerprint(path) == "" {
		t.Fatal("closed file returned empty fingerprint")
	}
	_, done, err := repairConn(t.Context(), path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("fingerprint succeeded while probe connection open: %q", got)
	}
	if kept, why := st.forensicBackup(path); kept != "" || !strings.Contains(why, "still has") {
		t.Fatalf("forensicBackup succeeded while probe open: %q, %q", kept, why)
	}
	done()
	if st.fingerprint(path) == "" {
		t.Fatal("closed probe connection left raw reads blocked")
	}
	_, release, err := exclusiveRepair(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("fingerprint succeeded during exclusiveRepair: %q", got)
	}
	release()
	if st.fingerprint(path) == "" {
		t.Fatal("released exclusiveRepair left raw reads blocked")
	}
	first, second := trackRepair(path), trackRepair(path)
	first()
	first()
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("duplicate release prematurely unblocked raw reads: %q", got)
	}
	second()
	if st.fingerprint(path) == "" {
		t.Fatal("final release left raw reads blocked")
	}
}

// Strategy failures advance to the next strategy; unrepairable read-only copies return the final failure (non-unavailable).
func TestFailingStrategyHandsOnToTheNext(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	rawRun(t, path, "PRAGMA journal_mode=DELETE")
	doubleSearchEntry(t, path)
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	strategy, failure, unavailable := runStrategies(t.Context(), path)
	if access(path) == nil {
		// Root/privileged users can write 0400 files, so dedup_schema succeeds normally.
		if strategy != "dedup_schema" || unavailable {
			t.Fatalf("unexpected strategy outcome on writable file: %q, %q, unavailable=%v", strategy, failure, unavailable)
		}
		return
	}
	if strategy != "" || unavailable || !strings.Contains(failure, "readonly") {
		t.Fatalf("unexpected outcome on read-only file: %q, %q, unavailable=%v", strategy, failure, unavailable)
	}
}

// Unprobed read-only or canceled states abort strategy execution as unavailable without mutating the copy.
func TestUnavailableProbeOfTheCopyEndsTheRun(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	rawRun(t, path, "PRAGMA journal_mode=DELETE")
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	sum := fileSum(t, path)
	strategy, failure, unavailable := runStrategies(t.Context(), path)
	if access(path) == nil {
		// Privileged users can write 0400 files, so rebuild_fts passes.
		if strategy != "rebuild_fts" || unavailable {
			t.Fatalf("unexpected outcome on writable healthy copy: %q, %q, unavailable=%v", strategy, failure, unavailable)
		}
	} else {
		if strategy != "" || !unavailable || failure == "" {
			t.Fatalf("unexpected outcome when probe unavailable: %q, %q, unavailable=%v", strategy, failure, unavailable)
		}
		if fileSum(t, path) != sum {
			t.Fatal("unavailable probe run modified scratch file")
		}
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if strategy, failure, unavailable := runStrategies(ended, path); strategy != "" || !unavailable || failure == "" {
		t.Fatalf("canceled run = %q, %q, unavailable=%v", strategy, failure, unavailable)
	}
}

// writable repairs read-only directories (preserving sticky bit) and sidecars inside home, while skipping sqlite URIs.
func TestWritableMendsTheFolderAndJournalsInside(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sessions.db")
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.WriteFile(name, []byte("x"), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o500|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	// Restore directory write bit for TempDir cleanup.
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	// Root skips chmod errors; check whether this user needed repair.
	mended := access(dir) != nil
	if err := writable(path, home, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dir, path, path + "-wal", path + "-shm"} {
		if err := access(name); err != nil {
			t.Fatalf("%s remained read-only: %v", name, err)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSticky == 0 || mended && info.Mode().Perm()&0o700 != 0o700 {
			t.Fatalf("unexpected repaired directory mode: %v", info.Mode())
		}
	}
	if err := writable("file:"+path+"?mode=ro", home, false); err != nil {
		t.Fatal(err)
	}
}

// An unopenable repair lock directory blocks repair just like a held lock, probing health first before failing with ErrContention.
func TestRepairLockThatCantBeOpened(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	if err := os.Mkdir(path+".repair.lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".repair.lock", "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil || !repaired.Repaired || repaired.Strategy != "repaired_by_other_process" {
		t.Fatalf("healthy file behind unopenable lock = %+v, %v", repaired, err)
	}
	staleTreeIndex(t, path, "idx_messages_session")
	sum := fileSum(t, path)
	repaired, err = st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("corrupt file behind unopenable lock = %+v, %v", repaired, err)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("lock-blocked repair modified file, wrote backup, or recorded attempt")
	}
}

// A refused backup aborts repair before locking exclusively or modifying the database.
func TestRefusedBackupStopsTheRepair(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	sum := fileSum(t, path)
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	other := &store{db: db, path: path, config: st.config}
	other.holding(path)
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "backup was refused") ||
		!strings.Contains(repaired.Failure, "still has") {
		t.Fatalf("surgery after refused backup = %+v", repaired)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("backup-refused repair modified file, wrote backup, or recorded attempt")
	}
	if opensCleanly(t.Context(), path).Healthy() {
		t.Fatal("backup-refused repair repaired the file")
	}
	runtime.KeepAlive(other)
}

// Failed forensic backup cleans up staging files and reports the copy failure.
func TestForensicBackupThatFailsLeavesNoCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("damaged page "), 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	// Restore directory write bit for TempDir cleanup.
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	kept, why := (&store{}).forensicBackup(path)
	if probe, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		// Root / Windows ignore directory 0500 read-only checks.
		probe.Close()
		if kept == "" {
			t.Fatalf("backup failed in writable dir: %s", why)
		}
		return
	}
	if kept != "" || !strings.Contains(why, "backup copy failed") {
		t.Fatalf("backup in read-only dir = %q, %q", kept, why)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), backupInfix) || strings.Contains(entry.Name(), stagingInfix) {
			t.Fatalf("failed backup left %s", entry.Name())
		}
	}
}

// Non-database files exhaust all repair strategies while keeping a forensic backup, preserving bytes, and recording a failed attempt.
func TestRepairOfAFileThatIsNoDatabase(t *testing.T) {
	t.Parallel()
	st, _, _ := repairFixture(t)
	path := filepath.Join(t.TempDir(), "state.db")
	t.Cleanup(func() { unlatch(path) })
	garbage := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte("\x00\xde\xad\xbe\xef"), 200)...)
	if err := os.WriteFile(path, garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Failure == "" || repaired.Backup == "" || !fsx.IsFile(repaired.Backup) {
		t.Fatalf("surgery on garbage file = %+v", repaired)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, garbage) {
		t.Fatalf("repair modified unrepairable file: %v", err)
	}
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("attempt ledger count = %d, want 1", ledger.Failed)
	}
}

// An unremovable stale scratch file aborts repair before probing, backing up, or counting against budget.
func TestStaleWorkingCopyThatStaysStopsTheRepair(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	scratch := path + ".repair-scratch"
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := fileSum(t, path)
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "could not be removed") {
		t.Fatalf("surgery behind locked scratch dir = %+v", repaired)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("scratch-blocked repair modified file, wrote backup, or recorded attempt")
	}
}

// dedupSchema increments schema_version only when removing duplicate rows; dropSearch increments twice (delete + VACUUM).
func TestCatalogEditsMoveTheSchemaCookie(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	edit := func(run func(context.Context, *sql.Conn) error) (before, after int64) {
		t.Helper()
		conn, done, err := repairConn(t.Context(), path, "mode=rw&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		read := func() int64 {
			var version int64
			if _, err := conn.ExecContext(t.Context(), "PRAGMA writable_schema=ON"); err != nil {
				t.Fatal(err)
			}
			if err := conn.QueryRowContext(t.Context(), "PRAGMA schema_version").Scan(&version); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(t.Context(), "PRAGMA writable_schema=OFF"); err != nil {
				t.Fatal(err)
			}
			return version
		}
		before = read()
		if err := run(t.Context(), conn); err != nil {
			t.Fatal(err)
		}
		return before, read()
	}
	if before, after := edit(dedupSchema); after != before {
		t.Fatalf("no-op dedupSchema bumped schema_version from %d to %d", before, after)
	}
	doubleSearchEntry(t, path)
	if before, after := edit(dedupSchema); after != before+1 {
		t.Fatalf("dedupSchema bumped schema_version from %d to %d, want +1", before, after)
	}
	if before, after := edit(dropSearch); after != before+2 {
		t.Fatalf("dropSearch bumped schema_version from %d to %d, want +2", before, after)
	}
}

// Repair restores the configured journal mode on its connection and records the pre-repair mode.
func TestRepairSetsTheJournalModeTheSettingsAsk(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	for _, want := range []string{sqliteconfig.WAL, sqliteconfig.Delete} {
		if err := st.config.Set(sqliteconfig.JournalMode, want); err != nil {
			t.Fatal(err)
		}
		rawRun(t, path, "PRAGMA journal_mode=DELETE")
		staleTreeIndex(t, path, "idx_messages_session")
		repaired, err := st.surgery(t.Context(), path, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if !repaired.Repaired || repaired.JournalBefore != sqliteconfig.Delete || headerMode(path) != want {
			t.Fatalf("configured=%s repair=%+v final_mode=%s", want, repaired, headerMode(path))
		}
	}
}

// A read-only failure during restoreMode leaves the database healthy in its existing journal mode.
func TestFailedJournalRestoreLeavesTheMode(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	if err := st.config.Set(sqliteconfig.JournalMode, sqliteconfig.WAL); err != nil {
		t.Fatal(err)
	}
	rawRun(t, path, "PRAGMA journal_mode=DELETE")
	conn, done, err := repairConn(t.Context(), path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	st.restoreMode(t.Context(), conn, path, sqliteconfig.Delete)
	if got := headerMode(path); got != sqliteconfig.Delete {
		t.Fatalf("mode changed despite read-only connection: %s", got)
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("post-restore opensCleanly = %+v", got)
	}
}

// Exclusive SQLite snapshotting captures uncheckpointed WAL rows without dropping database state.
func TestRepairSnapshotHoldsTheCommittedLog(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	doctorLeftFrames(t, path)
	guard, release, err := exclusiveRepair(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	scratch := path + ".repair-scratch"
	err = guard.Snapshot(t.Context(), scratch, time.Second)
	release()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlitex.Remove(scratch) })
	if n := rawCount(t, scratch, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("scratch copy retained %d of 50 WAL rows", n)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("source database retained %d of 50 WAL rows", n)
	}
}

// Unsuccessful repair preserves uncheckpointed WAL data while recording the failed attempt.
func TestFailedRepairKeepsTheCommittedLog(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	smashSessions(t, path)
	doctorLeftFrames(t, path)
	if !fsx.IsFile(path + "-wal") {
		t.Fatal("fixture did not leave -wal file")
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Failure == "" {
		t.Fatalf("surgery on structural corruption = %+v", repaired)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("failed repair retained %d of 50 WAL rows", n)
	}
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("attempt ledger count = %d, want 1", ledger.Failed)
	}
}

// Normal row commits in DELETE or WAL mode do not change fingerprint, whereas DDL, VACUUM, or truncation do.
func TestFingerprintIgnoresCommitsOfTheDatabase(t *testing.T) {
	t.Parallel()
	st := &store{}
	for _, mode := range []string{"DELETE", "WAL"} {
		path := filepath.Join(t.TempDir(), "state.db")
		rawRun(t, path, "PRAGMA journal_mode="+mode, `CREATE TABLE fill (id INTEGER PRIMARY KEY, body TEXT)`,
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600) INSERT INTO fill SELECT i, printf('%400d', i) FROM n`)
		before := st.fingerprint(path)
		if before == "" {
			t.Fatalf("%s: empty initial fingerprint", mode)
		}
		for i := range repairBudget {
			if st.budgetSpent(path) {
				t.Fatalf("%s: budget spent prematurely at %d", mode, i)
			}
			st.recordRepair(path, false)
			rawRun(t, path, fmt.Sprintf(`UPDATE fill SET body = 'peer %d' WHERE id = 300`, i))
			if got := st.fingerprint(path); got != before {
				t.Fatalf("%s: normal commit changed fingerprint from %s to %s", mode, before, got)
			}
		}
		if !st.budgetSpent(path) {
			t.Fatalf("%s: budget not spent after commits", mode)
		}
		for _, statement := range []string{`CREATE TABLE healed (x)`, `CREATE INDEX fill_body ON fill (body)`, `VACUUM`} {
			was := st.fingerprint(path)
			rawRun(t, path, statement)
			if st.fingerprint(path) == was {
				t.Fatalf("%s: %s did not alter fingerprint", mode, statement)
			}
		}
		was := st.fingerprint(path)
		if err := os.Truncate(path, 4096); err != nil {
			t.Fatal(err)
		}
		if st.fingerprint(path) == was {
			t.Fatalf("%s: truncation did not alter fingerprint", mode)
		}
	}
}

// repairConn enables full checkpoint/commit sync barriers on macOS and operates in autocommit mode so VACUUM works.
func TestRepairConnectionsSyncInFullOnMacOS(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	conn, done, err := repairConn(t.Context(), path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var fullsync, synchronous int
	if err := conn.QueryRowContext(t.Context(), "PRAGMA checkpoint_fullfsync").Scan(&fullsync); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" && (fullsync != 1 || synchronous != 2) {
		t.Fatalf("macOS repairConn checkpoint_fullfsync=%d synchronous=%d", fullsync, synchronous)
	}
	if _, err := conn.ExecContext(t.Context(), "CREATE TABLE repair_autocommit (x)"); err != nil {
		t.Fatal(err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'repair_autocommit'`); n != 1 {
		t.Fatalf("new table count visible externally = %d, want 1", n)
	}
	// VACUUM requires autocommit mode.
	if _, err := conn.ExecContext(t.Context(), "VACUUM"); err != nil {
		t.Fatalf("VACUUM on repairConn failed: %v", err)
	}
}

// Concurrent repair calls serialize under the repair lock: the first repairs with a single backup and the second finds it healthy.
func TestConcurrentRepairsOfOneFileMendItOnce(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	doubleSearchEntry(t, path)
	answers := make([]sessions.Repaired, 2)
	failures := make([]error, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() { answers[i], failures[i] = st.surgery(t.Context(), path, true, false) })
	}
	wg.Wait()
	strategies := map[string]bool{}
	for i, answer := range answers {
		if failures[i] != nil || !answer.Repaired {
			t.Fatalf("repair %d = %+v, %v", i, answer, failures[i])
		}
		strategies[answer.Strategy] = true
	}
	if !strategies["dedup_schema"] || !strategies["already_healthy"] && !strategies["repaired_by_other_process"] {
		t.Fatalf("concurrent repair strategies = %v", strategies)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("concurrent repairs created %d backups: %v", len(backups), backups)
	}
	if !opensCleanly(t.Context(), path).Healthy() || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("file remained unhealthy or retained attempt ledger")
	}
}

// Canceled snapshots clean up scratch files and canceled promotions leave source data intact.
func TestInterruptedRepairCopiesChangeNothing(t *testing.T) {
	t.Parallel()
	_, path, _ := repairFixture(t)
	scratch := path + ".repair-scratch"
	guard, release, err := exclusiveRepair(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := guard.Snapshot(ended, scratch, time.Second); err == nil {
		t.Fatal("canceled Snapshot succeeded")
	}
	if fsx.Lexists(scratch) {
		t.Fatal("canceled Snapshot left scratch file")
	}
	if err := guard.Snapshot(t.Context(), scratch, time.Second); err != nil {
		t.Fatal(err)
	}
	rawRun(t, scratch, "DELETE FROM messages")
	if err := guard.Promote(ended, scratch, time.Second); err == nil {
		t.Fatal("canceled Promote succeeded")
	}
	release()
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages`); n != 10 {
		t.Fatalf("message count after canceled Promote = %d, want 10", n)
	}
}

// rawSafe skips the caller's own store (avoiding mutex deadlock during open-time repair) while blocking other open stores.
func TestRawReadsSkipTheCallersOwnStore(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	st.mu.Lock()
	print := st.fingerprint(path)
	st.mu.Unlock()
	if print == "" {
		t.Fatal("caller's closed store blocked raw read")
	}
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	other := &store{db: db, path: path, config: st.config}
	other.holding(path)
	st.mu.Lock()
	print = st.fingerprint(path)
	st.mu.Unlock()
	if print != "" {
		t.Fatalf("another open store failed to block raw read: %q", print)
	}
	runtime.KeepAlive(other)
}

// open auto-repairs a corrupt catalog at most once per process; subsequent corruption on reopen returns ErrMalformedSchema.
func TestOpenRepairsADamagedCatalogOnce(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	doubleSearchEntry(t, path)
	if _, err := st.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("open-time repair created %d backups, want 1", len(backups))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 10 {
		t.Fatalf("FTS match count after open repair = %d, want 10", n)
	}
	doubleSearchEntry(t, path)
	if _, err := st.open(t.Context()); !errors.Is(err, fault.ErrMalformedSchema) {
		t.Fatalf("second open on corrupt catalog = %v, want ErrMalformedSchema", err)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("second open triggered extra repair (%d backups)", len(backups))
	}
}
