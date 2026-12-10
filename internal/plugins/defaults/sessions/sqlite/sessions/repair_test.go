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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// repairFixture opens a store in a folder of its own with one session and ten messages, then closes it, so nothing in the process holds
// the file. It returns the store, the database file and the session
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

// rawRun runs each statement on one connection of its own to the database at path, the store's functions registered, and closes it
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

// repairExecErr runs one statement on a connection of its own to the database at path, the store's functions registered, and returns
// what SQLite answered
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

// repairCookie reads the schema cookie of the database at path on a repair connection, with writes to the catalog allowed so a damaged
// catalog reads too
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

// rawCount runs a counting query on a connection of its own to the database at path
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

// fileSum returns a digest of the bytes of the file at path
func fileSum(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// identityOf returns the identity of the file at path, failing the test when the system can't say
func identityOf(t *testing.T, path string) sqlitex.Identity {
	t.Helper()
	id, ok := sqlitex.IdentityAt(path)
	if !ok {
		t.Fatalf("the identity of %s can't be read", path)
	}
	return id
}

// doubleSearchEntry puts a second catalog entry for the word index in the database, after which SQLite refuses every statement on it
func doubleSearchEntry(t *testing.T, path string) {
	t.Helper()
	rawRun(t, path, "PRAGMA writable_schema=ON", `INSERT INTO sqlite_master (type, name, tbl_name, rootpage, sql) SELECT type, name, tbl_name, `+
		`rootpage, sql FROM sqlite_master WHERE name = 'messages_fts'`)
}

// staleTreeIndex leaves the b-tree of an index empty while its definition covers every row, the state integrity_check reports as the
// wrong number of entries in the index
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

// smashSessions overwrites the root page of the sessions table, damage in the pages of a table that no strategy mends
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

// A file whose catalog holds the word index twice fails every statement, journal mode included. The repair takes a backup, heals the copy
// by removing the doubled entry, writes it over the file without replacing it, moves the schema cookie so other connections read the
// catalog again, and the search reads the messages again
func TestRepairHealsADoubledCatalogEntry(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	doubleSearchEntry(t, path)
	if err := repairExecErr(t, path, "PRAGMA journal_mode"); !schemaMalformed(err) {
		t.Fatalf("the journal mode of a doubled catalog read %v, and every statement fails on the catalog", err)
	}
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || verdict.Unavailable || !strings.Contains(verdict.Reason, "malformed") {
		t.Fatalf("a doubled catalog entry probes %+v", verdict)
	}
	cookie := repairCookie(t, path)
	before := identityOf(t, path)
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "dedup_schema" || repaired.Failure != "" {
		t.Fatalf("the repair answered %+v", repaired)
	}
	if repaired.Backup == "" || !fsx.IsFile(repaired.Backup) || !strings.HasPrefix(filepath.Base(repaired.Backup), filepath.Base(path)+backupInfix) {
		t.Fatalf("the repair kept no forensic copy: %q", repaired.Backup)
	}
	if identityOf(t, path) != before {
		t.Fatal("the repair replaced the database file instead of writing the mended pages into it")
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("the repaired file probes %+v", got)
	}
	if got := repairCookie(t, path); got == cookie {
		t.Fatalf("the schema cookie stayed at %d through the repair, so other connections keep the catalog they read", got)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 10 {
		t.Fatalf("the search finds %d messages after the repair, and the file holds 10", n)
	}
	if fsx.Lexists(path + ".repair-scratch") {
		t.Fatal("the working copy of the repair is left beside the database")
	}
	if fsx.Lexists(path + attemptsSuffix) {
		t.Fatal("a mended file keeps a repair ledger")
	}
}

// An index whose b-tree lost its entries is found by the probe, and the repair rebuilds it from its table after the search index rebuild
// did not help. The file keeps its write-ahead journal mode, and the repair reports the mode it had
func TestRepairRebuildsAStaleIndex(t *testing.T) {
	t.Parallel()
	st, path, id := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || !strings.Contains(verdict.Reason, "wrong # of entries in index idx_messages_session") {
		t.Fatalf("a stale index probes %+v", verdict)
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "reindex_btree" || repaired.Backup != "" {
		t.Fatalf("the repair answered %+v", repaired)
	}
	if backups := malformedBackups(path); len(backups) != 0 {
		t.Fatalf("a repair without a backup made one: %v", backups)
	}
	if repaired.JournalBefore != sqliteconfig.WAL || headerMode(path) != sqliteconfig.WAL {
		t.Fatalf("the journal mode went from %q to %q", repaired.JournalBefore, headerMode(path))
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("the file with its rebuilt index probes %+v, and its integrity check passes again", got)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages INDEXED BY idx_messages_session WHERE session_id = ?`, id); n != 10 {
		t.Fatalf("the rebuilt index finds %d messages, and the session has 10", n)
	}
}

// A stale row in the tables of a search index at the next segment number makes every new message fail while reads and the integrity check
// pass, in each of the three indexes. The write probe, which flushes each index inside its rolled back write, finds it by the constraint
// that fails, and the index rebuild heals it so a message can be written again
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
				t.Fatalf("a message written over a stale segment of %s answered %v, and it fails on the constraint", table, err)
			}
			verdict := opensCleanly(t.Context(), path)
			if verdict.Healthy() || verdict.Unavailable || !strings.Contains(verdict.Reason, "constraint failed") {
				t.Fatalf("a stale segment of %s probes %+v, and only the write probe's flush finds it", table, verdict)
			}
			if n := rawCount(t, path, `SELECT COUNT(*) FROM sessions`); n != 1 {
				t.Fatalf("the probe left %d sessions, and it rolls its write back", n)
			}
			if structuralDamage(t.Context(), path) {
				t.Fatal("damage confined to the search index is counted as structural")
			}
			repaired, err := st.surgery(t.Context(), path, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if !repaired.Repaired || repaired.Strategy != "rebuild_fts" {
				t.Fatalf("the repair answered %+v", repaired)
			}
			if got := opensCleanly(t.Context(), path); !got.Healthy() {
				t.Fatalf("the repaired file probes %+v", got)
			}
			if err := appended("after"); err != nil {
				t.Fatalf("a message written after the repair answered %v", err)
			}
			if n := rawCount(t, path, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != 11 {
				t.Fatalf("the session holds %d messages after a write past the repair, and it holds 11", n)
			}
		})
	}
}

// Garbage over the blocks of the word index fails its reads and its writes while the messages read as they were, the damage the
// read and the write probe find without counting it as structural. The index rebuild heals it from the messages, and the search and
// new messages work again with every message kept
func TestRepairHealsADamagedSearchIndex(t *testing.T) {
	t.Parallel()
	st, path, id := repairFixture(t)
	rawRun(t, path, `UPDATE messages_fts_data SET block = X'DEADBEEFDEADBEEFDEADBEEFDEADBEEF'`)
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages`); n != 10 {
		t.Fatalf("the messages read %d rows over a damaged search index, and they hold 10", n)
	}
	verdict := opensCleanly(t.Context(), path)
	if verdict.Healthy() || verdict.Unavailable {
		t.Fatalf("a damaged search index probes %+v", verdict)
	}
	if structuralDamage(t.Context(), path) {
		t.Fatal("damage confined to the search index is counted as structural")
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "rebuild_fts" {
		t.Fatalf("the repair answered %+v", repaired)
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("the repaired file probes %+v", got)
	}
	if err := repairExecErr(t, path, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('`+id+
		`', 'user', 'quick brown fox after the repair', 99, 'after')`); err != nil {
		t.Fatalf("a message written after the repair answered %v", err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 11 {
		t.Fatalf("the search finds %d messages after the repair, and 11 hold the word", n)
	}
}

// Damage in the pages of a table defeats every strategy. The file is left byte for byte as it was, no working copy stays, the backup is
// taken once and reused while the damage is the same, each run counts one failure, and once the budget is spent the repair stops at once
// with the way to rescue the sessions
func TestFailedRepairLeavesTheFileAndSpendsTheBudget(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	smashSessions(t, path)
	if !structuralDamage(t.Context(), path) {
		t.Fatal("damage in the pages of the sessions table is not counted as structural")
	}
	sum := fileSum(t, path)
	for run := 1; run <= repairBudget; run++ {
		repaired, err := st.surgery(t.Context(), path, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if repaired.Repaired || repaired.Failure == "" || repaired.Backup == "" {
			t.Fatalf("run %d of the repair answered %+v", run, repaired)
		}
		if fileSum(t, path) != sum {
			t.Fatalf("run %d of the repair changed the damaged file", run)
		}
		if fsx.Lexists(path + ".repair-scratch") {
			t.Fatalf("run %d left its working copy", run)
		}
		if ledger := readLedger(path); ledger.Failed != run || ledger.Fingerprint != st.fingerprint(path) {
			t.Fatalf("after run %d the ledger reads %+v", run, ledger)
		}
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("three runs over the same damage left %d backups: %v", len(backups), backups)
	}
	if !st.budgetSpent(path) {
		t.Fatal("three failures on the same file leave the budget open")
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "Rescue in /storage") ||
		!strings.Contains(repaired.Failure, filepath.Base(path)+attemptsSuffix) ||
		!strings.Contains(repaired.Failure, "Do not open the database with a sqlite3 shell") {
		t.Fatalf("a spent budget answered %+v", repaired)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("a spent budget left %d backups, and it copies nothing", len(backups))
	}
}

// Another connection holding the file refuses the repair before anything is copied, and a refusal counts nothing against the budget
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
		t.Fatalf("a held file answered %+v, %v", repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a refused repair made a backup or counted a failure")
	}
}

// A connection that only read the file and stays open refuses the repair too, before the file is probed, so a file that opens cleanly is
// not answered as healthy while another connection could still write it, and nothing is copied or counted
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
		t.Fatalf("the reader counted %d messages: %v", n, err)
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("a file a reader holds answered %+v, %v", repaired, err)
	}
	if repaired.Backup != "" || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a refused repair made a backup or counted a failure")
	}
}

// A repair queued behind the repair lock of another holder stops when it can't take the lock, changes nothing and counts nothing
func TestRepairStopsBehindTheRepairLock(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	release, held, _, err := fsx.LockRecorded(t.Context(), path+".repair.lock", 0)
	if err != nil || !held {
		t.Fatalf("the test could not take the repair lock: %v", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	repaired, err := st.surgery(ctx, path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("a repair behind the lock answered %+v, %v", repaired, err)
	}
	if len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a repair behind the lock made a backup or counted a failure")
	}
}

// A repair that waits at the repair lock while the repair ahead of it spends the last of the budget stops once it has the lock, before
// anything is copied, and counts nothing more. Whichever reading of the ledger sees the spent budget first stops it, and once the repair
// waits at the lock only the reading under the lock can
func TestRepairReadsTheBudgetAgainUnderTheLock(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	sum := fileSum(t, path)
	release, held, _, err := fsx.LockRecorded(t.Context(), path+".repair.lock", 0)
	if err != nil || !held {
		t.Fatalf("the test could not take the repair lock: %v", err)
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
		t.Fatalf("a repair behind the lock of the one that spent the budget answered %+v, %v", repaired, refused)
	}
	if ledger := readLedger(path); ledger.Failed != repairBudget || fileSum(t, path) != sum || len(malformedBackups(path)) != 0 {
		t.Fatalf("a repair stopped by the spent budget counted %d failures, changed the file or made a backup", ledger.Failed)
	}
}

// A working copy an earlier repair left is removed before the probe, and a file found healthy under the lock is answered as healthy
// without a backup
func TestRepairRemovesAStaleWorkingCopy(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	for _, name := range append([]string{path + ".repair-scratch"}, sqlitex.Journals(path+".repair-scratch")...) {
		if err := os.WriteFile(name, []byte("left by a repair that stopped"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repaired, err := st.surgery(t.Context(), path, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !repaired.Repaired || repaired.Strategy != "already_healthy" || repaired.Backup != "" {
		t.Fatalf("a healthy file answered %+v", repaired)
	}
	for _, name := range append([]string{path + ".repair-scratch"}, sqlitex.Journals(path+".repair-scratch")...) {
		if fsx.Lexists(name) {
			t.Fatalf("%s is left after the repair", name)
		}
	}
}

// The repair task mends the store's own file, says what it did, and forgets the damage the process latched for the file
func TestRepairTaskMendsTheStoreFile(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	latch(path, "the test latched it")
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) }
	check := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true}, progress)
	if check == nil || !strings.Contains(check.Error(), "does not open cleanly") {
		t.Fatalf("a check of a damaged file answered %v", check)
	}
	if err := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: true}, progress); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(said, "\n"), how("reindex_btree")) {
		t.Fatalf("the repair said %q", said)
	}
	if _, ok := latched(path); ok {
		t.Fatal("the repaired file is still latched as damaged")
	}
	err := st.Maintain(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR}, progress)
	if _, ok := errors.AsType[*sessions.Unneeded](err); !ok {
		t.Fatalf("a repair of a healthy file answered %v", err)
	}
}

// The fingerprint leaves out the time of the last change and the header fields every commit moves, and follows every other change of
// the bytes and of the size. It is empty while a store of this process has the file open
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
		t.Fatalf("the fingerprint %q", first)
	}
	if err := os.Chtimes(path, time.Now(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != first {
		t.Fatal("a new modification time changed the fingerprint")
	}
	changed := bytes.Clone(data)
	changed[25], changed[93] = 'X', 'Y'
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != first {
		t.Fatal("a commit counter in the header changed the fingerprint")
	}
	changed[100] = 'Z'
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got == first {
		t.Fatal("a change of the head did not change the fingerprint")
	}
	if err := os.WriteFile(path, data[:len(data)-100], 0o600); err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got == first || !strings.HasPrefix(got, fmt.Sprintf("%d:", len(data)-100)) {
		t.Fatalf("a shorter file fingerprints %q", got)
	}
	holding := holdOpen(t, path)
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("a file a store of this process holds fingerprints %q", got)
	}
	if kept, why := st.forensicBackup(path); kept != "" || !strings.Contains(why, "still has") {
		t.Fatalf("a held file was copied for a backup: %q, %q", kept, why)
	}
	runtime.KeepAlive(holding)
}

// holdOpen lists a store of this process as having the file at path open, for as long as the store is reachable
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

// The ledger counts failures against the file in one form, starts over for a changed file, ignores a ledger that does not read, keeps
// counting under the recorded form while the fingerprint can't be read, writes nothing with no form to count against, and goes once the
// file is mended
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
		t.Fatal("the budget is spent before its last failure")
	}
	st.recordRepair(path, false)
	if !st.budgetSpent(path) {
		t.Fatal("the budget is open after its last failure")
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{2}, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if st.budgetSpent(path) {
		t.Fatal("a changed file inherits the spent budget")
	}
	st.recordRepair(path, false)
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("a changed file counts from %d", ledger.Failed)
	}
	if err := os.WriteFile(path+attemptsSuffix, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st.budgetSpent(path) {
		t.Fatal("a ledger that does not read spends the budget")
	}
	st.recordRepair(path, false)
	recorded := readLedger(path)
	if recorded.Failed != 1 || recorded.Fingerprint != st.fingerprint(path) {
		t.Fatalf("a ledger that did not read was followed by %+v", recorded)
	}
	holding := holdOpen(t, path)
	st.recordRepair(path, false)
	st.recordRepair(path, false)
	if ledger := readLedger(path); ledger.Failed != 3 || ledger.Fingerprint != recorded.Fingerprint {
		t.Fatalf("failures counted while the file was held read %+v", ledger)
	}
	if !st.budgetSpent(path) {
		t.Fatal("a held file hides its spent budget")
	}
	runtime.KeepAlive(holding)
	st.recordRepair(path, true)
	if fsx.Lexists(path + attemptsSuffix) {
		t.Fatal("a mended file keeps its ledger")
	}
	other := filepath.Join(t.TempDir(), "held.db")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	held := holdOpen(t, other)
	st.recordRepair(other, false)
	if fsx.Lexists(other + attemptsSuffix) {
		t.Fatal("a ledger was written with no form to count against")
	}
	runtime.KeepAlive(held)
}

// A forensic copy holds the database and its journals, is reused while the bytes stay the same, interior writes included, keeps only the
// newest copies with their journals, and never hands back staging debris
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
		t.Fatalf("the copy holds the journal %q", got)
	}
	if got, _ := os.ReadFile(first + "-wal"); string(got) != "log frames" {
		t.Fatalf("the copy holds the log %q", got)
	}
	if backups := malformedBackups(path); len(backups) != 1 || backups[0] != first {
		t.Fatalf("one copy with its journals counts as %v", backups)
	}
	if fsx.Lexists(filepath.Join(dir, "state.db"+stagingInfix+"20000101_000000")) {
		t.Fatal("staging debris of an earlier copy is left")
	}
	// A new time of the last change, with the bytes the same, is the same image
	if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	again, _ := st.forensicBackup(path)
	if again != first {
		t.Fatalf("the same bytes were copied again to %s", again)
	}
	data[len(data)/2] = '!'
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if third, _ := st.forensicBackup(path); third == first || third == "" {
		t.Fatalf("a write inside the file reused the copy %s", third)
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
		t.Fatalf("%d copies are kept: %v", len(backups), backups)
	}
	if fsx.Lexists(first) || fsx.Lexists(first+"-journal") || fsx.Lexists(first+"-wal") {
		t.Fatal("the oldest copy or its journals outlived the cap")
	}
	for _, kept := range backups {
		if !fsx.IsFile(kept+"-journal") || !fsx.IsFile(kept+"-wal") {
			t.Fatalf("the kept copy %s lost its journals", kept)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), stagingInfix) {
			t.Fatalf("staging copy %s is left", entry.Name())
		}
	}
}

// The headroom grows with the disk from its floor, and each copy is refused when it would eat into it, the working copy counting its
// compaction twice over
func TestRepairSpaceChecks(t *testing.T) {
	t.Parallel()
	if got := backupHeadroom(1 << 30); got != backupFloor {
		t.Fatalf("a small disk keeps %d free", got)
	}
	if got := backupHeadroom(100 << 30); got != 2<<30 {
		t.Fatalf("a disk of 100 GiB keeps %d free", got)
	}
	path := filepath.Join(t.TempDir(), "state.db")
	if why := backupShort(path, 100, 1000, 900); why != "" {
		t.Fatalf("a copy that leaves the headroom was refused: %s", why)
	}
	if why := backupShort(path, 101, 1000, 900); !strings.Contains(why, "only") {
		t.Fatalf("a copy that eats into the headroom was allowed: %q", why)
	}
	if why := scratchShort(path, 100, 1300, 1000); why != "" {
		t.Fatalf("a working copy with room for its compaction was refused: %s", why)
	}
	if why := scratchShort(path, 100, 1299, 1000); !strings.Contains(why, "compacting") {
		t.Fatalf("a working copy without room for its compaction was allowed: %q", why)
	}
	if why := backupRoom(filepath.Join(t.TempDir(), "missing.db")); why == "" {
		t.Fatal("a copy of a file whose size can't be read was allowed")
	}
	// A copy takes the write-ahead log with the main file, so the space it needs counts the log too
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
		t.Fatalf("a database of 1000 bytes with a log of 400 MiB needs %d, with %d free and %d kept: %q", need, free, room, why)
	}
}

// A copy of a small database gets the floor of time, and a large one the time the slowest copy speed takes, its journals included. A file
// that is not there counts for nothing
func TestSnapshotDeadlineScalesWithTheFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	if got, err := snapshotDeadline(path); err != nil || got != repairWait {
		t.Fatalf("a database that is not there gets %s: %v", got, err)
	}
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := snapshotDeadline(path); err != nil || got != repairWait {
		t.Fatalf("a small database gets %s: %v", got, err)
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
		t.Fatalf("4 GiB with the log gets %s, and the slowest copy takes %s: %v", got, want, err)
	}
}

// Only damage proves a failure that a retry would meet again, and a probe that met a lock, a full disk, a file it can't open or write
// could not run, while damage is a reason to repair
func TestRepairFailureKinds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		make               func(t *testing.T) (string, error)
		consumes, unprobed bool
	}{
		{"a damaged table", sqliteCorrupt, true, false},
		{"a file that is not a database", sqliteNotADatabase, true, false},
		{"another writer", sqliteBusy, false, true},
		{"a full disk", sqliteFull, false, true},
		{"a file that can't be opened", sqliteCantOpen, false, true},
		{"a read-only connection", sqliteReadOnly, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, raised := c.make(t)
			t.Cleanup(func() { unlatch(path) })
			if got := consumesAttempt(raised); got != c.consumes {
				t.Errorf("the failure consumes an attempt: %v", got)
			}
			if got := unprobed(raised); got != c.unprobed {
				t.Errorf("the failure leaves the probe unavailable: %v", got)
			}
		})
	}
	if consumesAttempt(context.DeadlineExceeded) || !unprobed(context.Canceled) {
		t.Error("an ended context counts as damage")
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if verdict := opensCleanly(t.Context(), missing); !verdict.Unavailable {
		t.Fatalf("a missing file probes %+v", verdict)
	}
	if fsx.Lexists(missing) {
		t.Fatal("the probe made the file")
	}
}

// Damage is structural when the integrity check names a tree or an index outside the search indexes, or the free page list, and a line
// it can't read counts for nothing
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
		{"Tree 40 page 40: a tree the catalog does not name", false},
		{"row 3 missing from index idx_messages_session", true},
		{"row 3 missing from index messages_fts_cjk_idx", false},
		{"wrong # of entries in index messages_fts_idx", false},
		{"a line the check never writes", false},
	}
	for _, c := range cases {
		if got := damageStructural([]string{c.line}, roots); got != c.want {
			t.Errorf("%q is structural: %v", c.line, got)
		}
	}
	if damageStructural(nil, roots) {
		t.Error("no lines are structural")
	}
}

// The scratch and its journals all go, what is not there counts as removed, and the process claims one repair of a file at open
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
			t.Fatalf("%s is left: %v", name, err)
		}
	}
	claimed := filepath.Join(t.TempDir(), "claimed.db")
	if !claimRepair(claimed) || claimRepair(claimed) {
		t.Fatal("the process claims the repair of one file other than once")
	}
	if !claimRepair(filepath.Join(t.TempDir(), "other.db")) {
		t.Fatal("a claim on one file refused another")
	}
}

// A read-only database file inside the settings folder is made writable before the open, and one outside it is refused with the command
// that fixes it, a write-ahead log with the warning to keep it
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
		t.Fatal("the file inside the settings folder is still read-only")
	}
	outside := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside+"-wal", []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	// The folder is removed after the test, which a read-only file stops on some systems
	t.Cleanup(func() { os.Chmod(outside+"-wal", 0o600) })
	if err := writable(outside, home, true); err != nil {
		t.Fatalf("a check of the folder alone looked at the files: %v", err)
	}
	err := writable(outside, home, false)
	if access(outside+"-wal") == nil {
		// This user writes every file whatever its permissions, as root does, so nothing is read-only to refuse
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), "chmod u+rw") || !strings.Contains(err.Error(), "Do not delete the -wal file") ||
		!strings.Contains(err.Error(), outside+"-wal") {
		t.Fatalf("a read-only log outside the settings folder answered %v", err)
	}
	if err := writable(":memory:", home, false); err != nil {
		t.Fatal(err)
	}
}

// A log that a closing connection removed between the listing and the check is gone and not read-only, and a file inside the settings
// folder that its owner writes already keeps its permissions
func TestWritableLeavesWhatNeedsNoMending(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if !usable(filepath.Join(home, "gone.db-wal")) {
		t.Fatal("a log that is gone counts as read-only")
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
			t.Fatalf("%s was changed from %v: %v", name, was, err)
		}
	}
}

// The ledger file reads back what the repair wrote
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
			t.Errorf("the ledger lacks %s: %s", key, data)
		}
	}
	if _, err := time.ParseInLocation("2006-01-02T15:04:05", fmt.Sprint(fields["last_attempt"]), time.Local); err != nil {
		t.Errorf("the time of the last attempt reads %v", fields["last_attempt"])
	}
}

// A raw read of a database waits for every connection a repair or a probe of this process has open on it, the guard that has the file
// alone included, since closing the read's descriptor would drop the locks they hold. Each connection counts until its own release
func TestRawReadsWaitForRepairConnections(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	if st.fingerprint(path) == "" {
		t.Fatal("a file no connection of this process has open has no fingerprint")
	}
	_, done, err := repairConn(t.Context(), path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("a file a probe of this process has open fingerprints %q", got)
	}
	if kept, why := st.forensicBackup(path); kept != "" || !strings.Contains(why, "still has") {
		t.Fatalf("a file a probe of this process has open was copied for a backup: %q, %q", kept, why)
	}
	done()
	if st.fingerprint(path) == "" {
		t.Fatal("a closed probe connection still keeps the raw reads out")
	}
	_, release, err := exclusiveRepair(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("a file the repair has alone fingerprints %q", got)
	}
	release()
	if st.fingerprint(path) == "" {
		t.Fatal("a released guard still keeps the raw reads out")
	}
	first, second := trackRepair(path), trackRepair(path)
	first()
	first()
	if got := st.fingerprint(path); got != "" {
		t.Fatalf("one release run twice let a raw read past the other connection: %q", got)
	}
	second()
	if st.fingerprint(path) == "" {
		t.Fatal("the raw reads stay out once every connection let go")
	}
}

// A strategy that fails on the copy, for whatever reason SQLite gives, is that strategy's failure, and the next one runs. A copy no
// strategy can write ends with the failure of the last strategy, which counts against the budget, and not as a copy that could not be
// checked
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
		// This user writes every file whatever its permissions, as root does, so the copy is mended as any other
		if strategy != "dedup_schema" || unavailable {
			t.Fatalf("a writable copy answered %q, %q, unavailable %v", strategy, failure, unavailable)
		}
		return
	}
	if strategy != "" || unavailable || !strings.Contains(failure, "readonly") {
		t.Fatalf("a copy no strategy can write answered %q, %q, unavailable %v", strategy, failure, unavailable)
	}
}

// A probe of the copy that could not run after a strategy says nothing of the copy, so the run ends as unavailable at once, with the copy
// as it was, and the repair counts nothing against the budget. Here the index rebuild passes over a copy it can't write, and the probe
// can't begin its rolled back write. An ended context ends the run the same way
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
		// This user writes every file whatever its permissions, as root does, so the healthy copy passes its probe
		if strategy != "rebuild_fts" || unavailable {
			t.Fatalf("a writable healthy copy answered %q, %q, unavailable %v", strategy, failure, unavailable)
		}
	} else {
		if strategy != "" || !unavailable || failure == "" {
			t.Fatalf("a copy whose probe could not write answered %q, %q, unavailable %v", strategy, failure, unavailable)
		}
		if fileSum(t, path) != sum {
			t.Fatal("a run that could not check the copy changed it")
		}
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if strategy, failure, unavailable := runStrategies(ended, path); strategy != "" || !unavailable || failure == "" {
		t.Fatalf("a run with an ended context answered %q, %q, unavailable %v", strategy, failure, unavailable)
	}
}

// Inside the settings folder a read-only folder gets read, write and search access for its owner and keeps its sticky bit, and a
// read-only log and shared memory get read and write access. A path SQLite opens as a URI is passed over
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
	// The folder is removed after the test, which a folder without write access stops
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	// This user writes every folder whatever its permissions, as root does, and then nothing is read-only to mend
	mended := access(dir) != nil
	if err := writable(path, home, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dir, path, path + "-wal", path + "-shm"} {
		if err := access(name); err != nil {
			t.Fatalf("%s is still read-only: %v", name, err)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSticky == 0 || mended && info.Mode().Perm()&0o700 != 0o700 {
			t.Fatalf("the folder was mended to %v", info.Mode())
		}
	}
	if err := writable("file:"+path+"?mode=ro", home, false); err != nil {
		t.Fatal(err)
	}
}

// A repair lock that can't be opened keeps the repair out as a lock another process holds does: a file found healthy is answered as
// mended by another repair, and a damaged one is refused unchanged with nothing copied or counted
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
		t.Fatalf("a healthy file behind a lock that can't be opened answered %+v, %v", repaired, err)
	}
	staleTreeIndex(t, path, "idx_messages_session")
	sum := fileSum(t, path)
	repaired, err = st.surgery(t.Context(), path, true, false)
	if !errors.Is(err, fault.ErrContention) || repaired.Repaired {
		t.Fatalf("a damaged file behind a lock that can't be opened answered %+v, %v", repaired, err)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a repair without its lock changed the file, made a backup or counted a failure")
	}
}

// A backup that is refused stops the repair before the file is taken alone: the file stays as it was, damaged, no copy is made and
// nothing counts against the budget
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
		t.Fatalf("a repair whose backup was refused answered %+v", repaired)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a repair whose backup was refused changed the file, made a backup or counted a failure")
	}
	if opensCleanly(t.Context(), path).Healthy() {
		t.Fatal("a repair whose backup was refused mended the file")
	}
	runtime.KeepAlive(other)
}

// A forensic copy that fails partway leaves no copy and no staging file beside the database, and says why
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
	// The folder is removed after the test, which a folder without write access stops
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	kept, why := (&store{}).forensicBackup(path)
	if probe, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		// This user makes files in a read-only folder, as root does and as Windows lets every user, so the copy is made
		probe.Close()
		if kept == "" {
			t.Fatalf("the copy failed in a folder this user can write: %s", why)
		}
		return
	}
	if kept != "" || !strings.Contains(why, "the backup copy failed") {
		t.Fatalf("a copy into a folder this user can't write answered %q, %q", kept, why)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), backupInfix) || strings.Contains(entry.Name(), stagingInfix) {
			t.Fatalf("a failed copy left %s", entry.Name())
		}
	}
}

// A file that is not a database is beyond every strategy: the repair answers the failure, keeps the forensic copy and leaves the file as
// it is, and counts the failure, since SQLite found the file damaged when the repair asked for it alone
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
		t.Fatalf("a file that is not a database answered %+v", repaired)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, garbage) {
		t.Fatalf("the repair changed a file it could not mend: %v", err)
	}
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("the ledger counts %d failures of a file that is not a database", ledger.Failed)
	}
}

// A working copy an earlier repair left that can't be removed stops the repair before the file is probed or copied, and counts nothing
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
		t.Fatalf("a repair behind a working copy that stays answered %+v", repaired)
	}
	if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("a repair behind a working copy that stays changed the file, made a backup or counted a failure")
	}
}

// An edit of the catalog moves the schema cookie, so other connections drop the schema they keep: the removal of doubled entries moves
// it once when it removed one and leaves it when nothing was doubled, and the drop of the search indexes moves it once before the
// compaction moves it again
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
		t.Fatalf("a catalog with nothing doubled moved the cookie from %d to %d", before, after)
	}
	doubleSearchEntry(t, path)
	if before, after := edit(dedupSchema); after != before+1 {
		t.Fatalf("removing a doubled entry moved the cookie from %d to %d", before, after)
	}
	if before, after := edit(dropSearch); after != before+2 {
		t.Fatalf("dropping the search indexes and compacting moved the cookie from %d to %d, and each moves it once", before, after)
	}
}

// The repair sets the journal mode the settings ask for on its own connection, and reports the mode the file had: a file that kept a
// rollback journal goes back to a write-ahead log, while settings that ask for delete keep the rollback journal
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
			t.Fatalf("with %s in the settings the repair answered %+v and left the file in %s", want, repaired, headerMode(path))
		}
	}
}

// A journal mode the repair can't set again on its connection leaves the file in the mode it has and the repair as it ended: the next open
// sets the mode. Here the connection can't write, so the switch to the write-ahead log the settings ask for fails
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
		t.Fatalf("a restore that could not switch left the file in %s", got)
	}
	if got := opensCleanly(t.Context(), path); !got.Healthy() {
		t.Fatalf("the file probes %+v after a restore that could not switch", got)
	}
}

// The repair copies the file through SQLite on the connection that has it alone, so the copy holds the rows committed into the write-ahead
// log that the main file lacks yet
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
		t.Fatalf("the copy holds %d of the 50 rows committed only into the log", n)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("the database holds %d of the 50 rows committed into its log after the copy", n)
	}
}

// A repair that fails on a file with rows committed only into its write-ahead log keeps those rows: the file is not repaired, and every
// committed row still reads
func TestFailedRepairKeepsTheCommittedLog(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	smashSessions(t, path)
	doctorLeftFrames(t, path)
	if !fsx.IsFile(path + "-wal") {
		t.Fatal("the fixture left no write-ahead log")
	}
	repaired, err := st.surgery(t.Context(), path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Repaired || repaired.Failure == "" {
		t.Fatalf("a repair of damage in the pages of a table answered %+v", repaired)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM doctor_filler`); n != 50 {
		t.Fatalf("the failed repair left %d of the 50 rows committed into the log", n)
	}
	if ledger := readLedger(path); ledger.Failed != 1 {
		t.Fatalf("the failed repair counts %d failures", ledger.Failed)
	}
}

// Commits of a database in either journal mode leave its fingerprint as it was, while a new table, a new index, a compaction and a cut
// change it, so the repair budget counts on through the writes a damaged file still takes and starts over for a file that changed
func TestFingerprintIgnoresCommitsOfTheDatabase(t *testing.T) {
	t.Parallel()
	st := &store{}
	for _, mode := range []string{"DELETE", "WAL"} {
		path := filepath.Join(t.TempDir(), "state.db")
		rawRun(t, path, "PRAGMA journal_mode="+mode, `CREATE TABLE fill (id INTEGER PRIMARY KEY, body TEXT)`,
			`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600) INSERT INTO fill SELECT i, printf('%400d', i) FROM n`)
		before := st.fingerprint(path)
		if before == "" {
			t.Fatalf("%s: the file has no fingerprint", mode)
		}
		for i := range repairBudget {
			if st.budgetSpent(path) {
				t.Fatalf("%s: the budget is spent after %d failures", mode, i)
			}
			st.recordRepair(path, false)
			rawRun(t, path, fmt.Sprintf(`UPDATE fill SET body = 'peer %d' WHERE id = 300`, i))
			if got := st.fingerprint(path); got != before {
				t.Fatalf("%s: a commit changed the fingerprint from %s to %s", mode, before, got)
			}
		}
		if !st.budgetSpent(path) {
			t.Fatalf("%s: the commits between the failures kept the budget open", mode)
		}
		for _, statement := range []string{`CREATE TABLE healed (x)`, `CREATE INDEX fill_body ON fill (body)`, `VACUUM`} {
			was := st.fingerprint(path)
			rawRun(t, path, statement)
			if st.fingerprint(path) == was {
				t.Fatalf("%s: %s left the fingerprint as it was", mode, statement)
			}
		}
		was := st.fingerprint(path)
		if err := os.Truncate(path, 4096); err != nil {
			t.Fatal(err)
		}
		if st.fingerprint(path) == was {
			t.Fatalf("%s: a cut left the fingerprint as it was", mode)
		}
	}
}

// A repair connection syncs checkpoints and commits in full on macOS, where fsync does not order writes, and takes each statement as a
// transaction of its own, so another connection sees a change at once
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
		t.Fatalf("on macOS a repair connection has checkpoint_fullfsync %d and synchronous %d", fullsync, synchronous)
	}
	if _, err := conn.ExecContext(t.Context(), "CREATE TABLE repair_autocommit (x)"); err != nil {
		t.Fatal(err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'repair_autocommit'`); n != 1 {
		t.Fatalf("another connection sees %d tables made on the repair connection, and it made one", n)
	}
	// A compaction runs only outside a transaction, which a repair connection never leaves open
	if _, err := conn.ExecContext(t.Context(), "VACUUM"); err != nil {
		t.Fatalf("the repair connection could not compact the file: %v", err)
	}
}

// Two repairs of one damaged file in this process take turns at the repair lock: one mends the file, the other finds it mended, and one
// forensic copy is made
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
			t.Fatalf("repair %d answered %+v, %v", i, answer, failures[i])
		}
		strategies[answer.Strategy] = true
	}
	if !strategies["dedup_schema"] || !strategies["already_healthy"] && !strategies["repaired_by_other_process"] {
		t.Fatalf("the two repairs ran %v", strategies)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("two repairs of one damage left %d backups: %v", len(backups), backups)
	}
	if !opensCleanly(t.Context(), path).Healthy() || fsx.Lexists(path+attemptsSuffix) {
		t.Fatal("the file is not mended, or a mended file keeps a ledger")
	}
}

// A copy into the working file or over the database that its context stops changes nothing: the working file is removed, and the
// database keeps every row, since SQLite writes the pages of a promotion in one transaction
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
		t.Fatal("a stopped copy into the working file succeeded")
	}
	if fsx.Lexists(scratch) {
		t.Fatal("a stopped copy left the working file")
	}
	if err := guard.Snapshot(t.Context(), scratch, time.Second); err != nil {
		t.Fatal(err)
	}
	rawRun(t, scratch, "DELETE FROM messages")
	if err := guard.Promote(ended, scratch, time.Second); err == nil {
		t.Fatal("a stopped promotion succeeded")
	}
	release()
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages`); n != 10 {
		t.Fatalf("a stopped promotion left %d messages, and the database held 10", n)
	}
}

// A store that opened the file before and holds its own mu, as its open does while it repairs a damaged catalog, reads the file's bytes
// without waiting on that mu, while another store of the process that has the file open still keeps the raw reads out
func TestRawReadsSkipTheCallersOwnStore(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	st.mu.Lock()
	print := st.fingerprint(path)
	st.mu.Unlock()
	if print == "" {
		t.Fatal("the caller's own closed store kept the raw read out")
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
		t.Fatalf("another store of the process with the file open let a raw read through: %q", print)
	}
	runtime.KeepAlive(other)
}

// An open that meets a damaged schema catalog repairs the file once, after a backup copy, and opens it. The process repairs a file once at
// most, so the same damage met again by a later open of the file is the open's own error
func TestOpenRepairsADamagedCatalogOnce(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	doubleSearchEntry(t, path)
	if _, err := st.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("the repair at the open left %d backups", len(backups))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if n := rawCount(t, path, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'fox'`); n != 10 {
		t.Fatalf("the search finds %d messages after the repair at the open, and the file holds 10", n)
	}
	doubleSearchEntry(t, path)
	if _, err := st.open(t.Context()); !errors.Is(err, fault.ErrMalformedSchema) {
		t.Fatalf("a second open of the same damage answered %v", err)
	}
	if backups := malformedBackups(path); len(backups) != 1 {
		t.Fatalf("the second open repaired again and left %d backups", len(backups))
	}
}
