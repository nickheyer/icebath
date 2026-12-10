package sessions

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// ledgerDB opens a database in memory on one connection with foreign keys on, like the store's own connections, and runs every table
// fragment on it
func ledgerDB(t *testing.T) *sql.DB {
	t.Helper()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for i, ddl := range tableFragments {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatalf("fragment %d: %v", i, err)
		}
	}
	return db
}

// ledgerRun runs the statement and fails the test when it fails
func ledgerRun(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// ledgerRefuses fails the test unless the statement fails with an error that has the words in it
func ledgerRefuses(t *testing.T, db *sql.DB, words, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err == nil || !strings.Contains(err.Error(), words) {
		t.Fatalf("%s %v: got %v, want a failure with %q", query, args, err, words)
	}
}

// ledgerSession adds a session row with the id
func ledgerSession(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	ledgerRun(t, db, `INSERT INTO sessions (id, profile, source, started_at) VALUES (?, 'default', 'app', 1)`, id)
}

// ledgerCount returns the number that the query counts
func ledgerCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// ledgerPlan fails the test unless SQLite reads the query through the index, with the arguments bound to the query's parameters the way
// the store binds them
func ledgerPlan(t *testing.T, db *sql.DB, index, query string, args ...any) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var steps []string
	found := false
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
		found = found || slices.Contains(strings.Fields(detail), index)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Errorf("%s reads %s, not the index %s", query, strings.Join(steps, "; "), index)
	}
}

// A process has one live epoch at a time, its retired epochs stay beside the next one, and an epoch number is never given twice, also
// after every row is gone
func TestEpochsAreOneLivePerProcessAndNeverRenumbered(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	begin := `INSERT INTO runtime_epochs (holder, instance, began_at) VALUES (?, 'i', 1)`
	ledgerRun(t, db, begin, "p1")
	ledgerRefuses(t, db, "UNIQUE constraint failed", begin, "p1")
	ledgerRun(t, db, begin, "p2")
	ledgerRun(t, db, `UPDATE runtime_epochs SET retired_at = 2 WHERE holder = 'p1'`)
	ledgerRun(t, db, begin, "p1")
	if live := ledgerCount(t, db, `SELECT COUNT(*) FROM runtime_epochs WHERE holder = 'p1' AND retired_at IS NULL`); live != 1 {
		t.Fatalf("p1 has %d live epochs", live)
	}
	high := ledgerCount(t, db, `SELECT MAX(epoch) FROM runtime_epochs`)
	ledgerRun(t, db, `DELETE FROM runtime_epochs`)
	ledgerRun(t, db, begin, "p3")
	if next := ledgerCount(t, db, `SELECT epoch FROM runtime_epochs WHERE holder = 'p3'`); next <= high {
		t.Fatalf("epoch %d was given again after %d", next, high)
	}
}

// A started input carries the epoch and generation that fence it, an input has a known intent and status, a sender's request is one
// input in a session, and a session with inputs on the ledger is not deleted under them. The two seeks that keep an API request id to one
// session, the takeover read and the reaper read each go through their own index
func TestAdmissionLedgerKeepsItsRules(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ledgerSession(t, db, "s1")
	ledgerSession(t, db, "s2")
	admit := `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent,
		status, owner_epoch, generation, created_at) VALUES (?, ?, 'api:k1', ?, '[]', '{}', 'd', ?, ?, ?, ?, 1)`
	ledgerRun(t, db, admit, "a1", "r1", "s1", "queue", "queued", nil, nil)
	ledgerRefuses(t, db, "CHECK constraint failed", admit, "a2", "r2", "s1", "queue", "started", 1, nil)
	ledgerRefuses(t, db, "CHECK constraint failed", admit, "a2", "r2", "s1", "queue", "started", nil, 1)
	ledgerRun(t, db, admit, "a2", "r2", "s1", "steer", "started", 1, 1)
	ledgerRefuses(t, db, "CHECK constraint failed", admit, "a3", "r3", "s1", "shove", "queued", nil, nil)
	ledgerRefuses(t, db, "CHECK constraint failed", admit, "a3", "r3", "s1", "queue", "settled", nil, nil)
	ledgerRefuses(t, db, "UNIQUE constraint failed", admit, "a3", "r1", "s1", "queue", "queued", nil, nil)
	ledgerRefuses(t, db, "UNIQUE constraint failed", admit, "a1", "r9", "s2", "queue", "queued", nil, nil)
	ledgerRun(t, db, admit, "a3", "r1", "s2", "redirect", "terminal", nil, nil)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", admit, "a4", "r4", "gone", "queue", "queued", nil, nil)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", `DELETE FROM sessions WHERE id = 's1'`)
	ledgerRun(t, db, `DELETE FROM admissions WHERE session_id = 's1'`)
	ledgerRun(t, db, `DELETE FROM sessions WHERE id = 's1'`)
	ledgerPlan(t, db, "idx_ledger_request", `SELECT 1 FROM admissions WHERE principal_id = 'p' AND request_id = 'r' AND session_id <> 's' LIMIT 1`)
	ledgerPlan(t, db, "idx_retired_admissions_request",
		`SELECT 1 FROM retired_admissions WHERE principal_id = 'p' AND request_id = 'r' AND session_id <> 's' LIMIT 1`)
	ledgerPlan(t, db, "idx_ledger_epoch", `SELECT admission_id FROM admissions WHERE owner_epoch = 1 AND status = 'started'`)
	ledgerPlan(t, db, "idx_retired_admissions_at", `SELECT admission_id FROM retired_admissions WHERE retired_at < 5`)
}

// Retired records outlive the sessions they name: a sweep's marker says that it expires and a user's says that it does not, a retired
// input keeps its sender's request for one session, a retired file is media or spillover, and a mutation receipt stays once its session
// is deleted
func TestRetiredRecordsOutliveTheirSessions(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ledgerSession(t, db, "s1")
	ledgerRun(t, db, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES ('f1', 's1', '{}', 1)`)
	ledgerRun(t, db, `DELETE FROM sessions WHERE id = 's1'`)
	if kept := ledgerCount(t, db, `SELECT COUNT(*) FROM mutation_receipts WHERE session_id = 's1'`); kept != 1 {
		t.Fatalf("the deleted session kept %d mutation receipts", kept)
	}
	ledgerRun(t, db, `INSERT INTO retired_sessions (session_id, retired_at) VALUES ('s1', 1)`)
	ledgerRun(t, db, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('s2', 1, 1)`)
	ledgerRefuses(t, db, "CHECK constraint failed", `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('s3', 1, 2)`)
	if lasting := ledgerCount(t, db, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = 's1' AND expires = 0`); lasting != 1 {
		t.Fatal("a marker written without expires is not kept for good")
	}
	ledgerPlan(t, db, "idx_retired_sessions_expiring", `SELECT session_id FROM retired_sessions WHERE expires = 1 AND retired_at < 5`)
	retire := `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, retired_at)
		VALUES (?, 1, 'r1', 'api:k1', ?, 'd', 'queue', 1)`
	ledgerRun(t, db, retire, "a1", "s1")
	ledgerRefuses(t, db, "UNIQUE constraint failed", retire, "a2", "s1")
	ledgerRun(t, db, retire, "a2", "s2")
	ledgerRun(t, db, `INSERT INTO retired_workers (execution_id, session_id, kind, owner_epoch, generation, last_sequence, receipts_json,
		retired_at) VALUES ('e1', 's1', 'child', 1, 1, 2, '[]', 1)`)
	ledgerPlan(t, db, "idx_retired_workers_at", `SELECT execution_id FROM retired_workers WHERE retired_at < 5`)
	ledgerRefuses(t, db, "CHECK constraint failed", `INSERT INTO retired_media (key, kind, value_json) VALUES ('m1', 'picture', '{}')`)
	ledgerRun(t, db, `INSERT INTO retired_media (key, kind, value_json) VALUES ('m1', 'media', '{}'), ('m2', 'spillover', '{}')`)
	ledgerPlan(t, db, "idx_retired_media_kind", `SELECT key, value_json FROM retired_media WHERE kind = 'media' ORDER BY key`)
}

// A local receipt stays while its session does and takes its segments when it goes, its target is read by its own index, and a session
// takes its history control, its API receipt and its declared API conversations with it when it goes
func TestReceiptsAndBindingsFollowTheirSessions(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ledgerSession(t, db, "s1")
	ledgerSession(t, db, "s2")
	ledgerRun(t, db, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		created_at) VALUES ('s1', 'default', 'local:p', 'r1', 'new', 's2', '{}', '{}', 1)`)
	ledgerRun(t, db, `INSERT INTO session_receipt_segments (segment_id, owner_id, position) VALUES ('s1', 's1', 0), ('s2', 's1', 1)`)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", `INSERT INTO session_receipt_segments (segment_id, owner_id, position)
		VALUES ('s3', 'none', 0)`)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", `DELETE FROM sessions WHERE id = 's1'`)
	ledgerPlan(t, db, "idx_receipts_target", `SELECT session_id FROM session_receipts WHERE target_id = 's2'`)
	ledgerPlan(t, db, "idx_receipt_segments_owner", `SELECT segment_id FROM session_receipt_segments WHERE owner_id = 's1' ORDER BY position`)
	ledgerRun(t, db, `DELETE FROM session_receipts WHERE session_id = 's1'`)
	if left := ledgerCount(t, db, `SELECT COUNT(*) FROM session_receipt_segments`); left != 0 {
		t.Fatalf("a deleted receipt left %d segments", left)
	}
	ledgerRun(t, db, `INSERT INTO history_controls (session_id, binding) VALUES ('s2', '["default", "local:p"]')`)
	ledgerRun(t, db, `INSERT INTO api_bindings (session_id, receipt_json) VALUES ('s2', '{}')`)
	ledgerRun(t, db, `INSERT INTO api_conversations (declared_key, session_id) VALUES ('k1', 's2'), ('k2', 's2')`)
	ledgerRun(t, db, `INSERT INTO api_conversations (declared_key, session_id) VALUES ('k3', 's1')`)
	ledgerRefuses(t, db, "UNIQUE constraint failed", `INSERT INTO api_conversations (declared_key, session_id) VALUES ('k1', 's1')`)
	ledgerRun(t, db, `DELETE FROM sessions WHERE id = 's2'`)
	for table, want := range map[string]int{"history_controls": 0, "api_bindings": 0, "api_conversations": 1} {
		if got := ledgerCount(t, db, `SELECT COUNT(*) FROM `+table); got != want {
			t.Errorf("%s has %d rows after the delete, want %d", table, got, want)
		}
	}
}
