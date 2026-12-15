package sqlitex

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestUntrustedRefusesAValueOverTheLimit verifies Untrusted caps computed value lengths, enforces read-only
// query_only mode, disables trusted_schema, and leaves no sidecar files beside the database.
func TestUntrustedRefusesAValueOverTheLimit(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "untrusted.sqlite")

	uri, err := URI(dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	setup, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE t(a INTEGER, b AS (zeroblob(8 << 20)) VIRTUAL)`,
		`INSERT INTO t(a) VALUES (1)`,
	} {
		if _, err := setup.Exec(stmt); err != nil {
			setup.Close()
			t.Fatalf("setup %q failed: %v", stmt, err)
		}
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	// Remove any sidecars created during setup so we can assert Untrusted creates none.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(dbPath + suffix)
	}

	ctx := context.Background()
	conn, done, err := Untrusted(ctx, dbPath, 1<<20)
	if err != nil {
		t.Fatalf("Untrusted failed: %v", err)
	}

	var length int
	err = conn.QueryRowContext(ctx, `SELECT length(b) FROM t`).Scan(&length)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "too big") {
		done()
		t.Fatalf("SELECT length(b) = (%d, %v), want 'too big' error", length, err)
	}

	var a int
	if err := conn.QueryRowContext(ctx, `SELECT a FROM t`).Scan(&a); err != nil || a != 1 {
		done()
		t.Fatalf("SELECT a = (%d, %v), want (1, nil)", a, err)
	}

	if _, err := conn.ExecContext(ctx, `INSERT INTO t(a) VALUES (2)`); err == nil {
		done()
		t.Fatal("INSERT unexpectedly succeeded on Untrusted read-only connection")
	}

	var trusted int
	if err := conn.QueryRowContext(ctx, `PRAGMA trusted_schema`).Scan(&trusted); err != nil || trusted != 0 {
		done()
		t.Fatalf("PRAGMA trusted_schema = (%d, %v), want (0, nil)", trusted, err)
	}

	done()

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(dbPath + suffix); err == nil {
			t.Errorf("Untrusted left sidecar file %s", dbPath+suffix)
		}
	}
}

// TestUntrustedRejectsNonPositiveLimit verifies zero and negative limits are rejected before reaching SQLITE_LIMIT_LENGTH.
func TestUntrustedRejectsNonPositiveLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, limit := range []int{0, -1, -1024} {
		conn, done, err := Untrusted(context.Background(), path, limit)
		if err == nil {
			done()
			t.Errorf("Untrusted(limit=%d) returned conn %v, nil error; want error", limit, conn)
		}
	}
}
