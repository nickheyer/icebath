package document

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

func buildSQLiteBytes(t *testing.T, stmts ...string) []byte {
	t.Helper()
	path := buildSQLiteFile(t, stmts...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func buildSQLiteFile(t *testing.T, stmts ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.sqlite")
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("exec %q failed: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSQLiteReportsATableThatComputesAnOverlongValue verifies an untrusted table whose virtual column computes a
// gigabyte blob is reported as unreadable while sibling tables still render their preview rows.
func TestSQLiteReportsATableThatComputesAnOverlongValue(t *testing.T) {
	data := buildSQLiteBytes(t,
		`CREATE TABLE big(a INTEGER, b AS (zeroblob(1000000000)) VIRTUAL)`,
		`INSERT INTO big(a) VALUES (1)`,
		`CREATE TABLE notes(id INTEGER, body TEXT)`,
		`INSERT INTO notes(id, body) VALUES (7, 'hello world')`,
	)
	out, err := New().Extract(context.Background(), data, "sample.sqlite", Using{})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if !strings.Contains(out, "## big") || !strings.Contains(out, "Unreadable:") || !strings.Contains(strings.ToLower(out), "too big") {
		t.Fatalf("expected ## big with Unreadable and 'too big', got:\n%s", out)
	}
	if !strings.Contains(out, "## notes") || !strings.Contains(out, "| 7 | hello world |") {
		t.Fatalf("expected notes preview rows, got:\n%s", out)
	}
}

// TestSQLiteShowsALargeStoredBlobByItsLength verifies stored blobs larger than sqliteLeastValue display their byte
// length rather than failing as unreadable.
func TestSQLiteShowsALargeStoredBlobByItsLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blob.sqlite")
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE files(id INTEGER, raw BLOB)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	blob := bytes.Repeat([]byte{0xab}, 2<<20)
	if _, err := db.Exec(`INSERT INTO files(id, raw) VALUES (1, ?)`, blob); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, err := New().Extract(context.Background(), data, "blob.sqlite", Using{})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if !strings.Contains(out, "<blob 2097152 bytes>") {
		t.Fatalf("expected <blob 2097152 bytes>, got:\n%s", out)
	}
	if strings.Contains(out, "Unreadable") {
		t.Fatalf("large stored blob was marked Unreadable:\n%s", out)
	}
}

// TestSQLitePreviewKeepsRowsTogetherAcrossColumnGroups verifies column-chunked sampling keeps values aligned per row
// in rowid order even when an index exists on another column, truncates long text cells to 80 chars with "...", and
// preserves integer storage class on DATETIME-declared columns.
func TestSQLitePreviewKeepsRowsTogetherAcrossColumnGroups(t *testing.T) {
	longText := strings.Repeat("a", 120)
	path := buildSQLiteFile(t,
		`CREATE TABLE items(id INTEGER, tag TEXT, stamp DATETIME)`,
		`CREATE INDEX idx_tag ON items(tag)`,
		`INSERT INTO items(id, tag, stamp) VALUES (1, 'charlie', 1700000001)`,
		`INSERT INTO items(id, tag, stamp) VALUES (2, 'alpha', 1700000002)`,
		fmt.Sprintf(`INSERT INTO items(id, tag, stamp) VALUES (3, '%s', 1700000003)`, longText),
	)
	ctx := context.Background()
	conn, done, err := sqlitex.Untrusted(ctx, path, sqliteSampleBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	cols, rows, omitted, err := sqliteSample(ctx, conn, quoteIdent("items"), sqliteSampleBudget)
	if err != nil {
		t.Fatalf("sqliteSample failed: %v", err)
	}
	if omitted != 0 || len(cols) != 3 || len(rows) != 3 {
		t.Fatalf("sqliteSample = (cols=%v, rows=%d, omitted=%d), want 3 cols, 3 rows, 0 omitted", cols, len(rows), omitted)
	}

	// Rowid order is id 1 (charlie), 2 (alpha), 3 (longText), NOT index order on tag.
	wantIDs := []int64{1, 2, 3}
	wantStamps := []int64{1700000001, 1700000002, 1700000003}
	for i := range 3 {
		if gotID, ok := rows[i][0].(int64); !ok || gotID != wantIDs[i] {
			t.Errorf("row %d id = %#v, want int64(%d)", i, rows[i][0], wantIDs[i])
		}
		if gotStamp, ok := rows[i][2].(int64); !ok || gotStamp != wantStamps[i] {
			t.Errorf("row %d DATETIME column = %#v, want int64(%d)", i, rows[i][2], wantStamps[i])
		}
	}
	if rows[0][1] != "charlie" || rows[1][1] != "alpha" {
		t.Errorf("row tags out of rowid order: row0=%v row1=%v", rows[0][1], rows[1][1])
	}

	cell := sqliteCell(rows[2][1])
	if len(cell) != sqliteCellChars || !strings.HasSuffix(cell, "...") {
		t.Errorf("sqliteCell(longText) = %q (len %d), want len %d ending in '...'", cell, len(cell), sqliteCellChars)
	}
	if got := sqliteCell(rows[0][2]); got != "1700000001" {
		t.Errorf("sqliteCell(DATETIME integer) = %q, want 1700000001", got)
	}
}

// TestSQLiteSampleCapsWideTablesAndChecksContext verifies wide tables are capped to sqliteMaxCols, omitted columns
// are reported, context cancellation stops column chunking, and other object names are escaped.
func TestSQLiteSampleCapsWideTablesAndChecksContext(t *testing.T) {
	totalCols := sqliteMaxCols + 25
	defs := make([]string, totalCols)
	vals := make([]string, totalCols)
	for i := range totalCols {
		defs[i] = fmt.Sprintf("c%d INTEGER", i)
		vals[i] = fmt.Sprintf("%d", i)
	}
	path := buildSQLiteFile(t,
		fmt.Sprintf("CREATE TABLE wide(%s)", strings.Join(defs, ", ")),
		fmt.Sprintf("INSERT INTO wide VALUES (%s)", strings.Join(vals, ", ")),
		"CREATE VIEW \"line1\nline2\" AS SELECT 1",
	)

	ctx := context.Background()
	conn, done, err := sqlitex.Untrusted(ctx, path, sqliteLeastValue)
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	cols, rows, omitted, err := sqliteSample(ctx, conn, quoteIdent("wide"), sqliteLeastValue)
	if err != nil {
		t.Fatalf("sqliteSample(wide) failed: %v", err)
	}
	if len(cols) != sqliteMaxCols || omitted != 25 || len(rows) != 1 || len(rows[0]) != sqliteMaxCols {
		t.Fatalf("wide sample = (cols=%d, omitted=%d, rows=%d), want (%d, 25, 1)", len(cols), omitted, len(rows), sqliteMaxCols)
	}

	overview, err := sqliteOverview(ctx, conn, sqliteLeastValue)
	if err != nil {
		t.Fatalf("sqliteOverview(wide) failed: %v", err)
	}
	if !strings.Contains(overview, "... 25 more columns omitted") {
		t.Fatalf("overview missing omitted-columns note:\n%s", overview)
	}
	if !strings.Contains(overview, "- view line1 line2") {
		t.Fatalf("overview did not escape newline in view name:\n%s", overview)
	}

	// Cancelled context stops sqliteSample immediately.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := sqliteSample(cancelled, conn, quoteIdent("wide"), sqliteLeastValue); !errors.Is(err, context.Canceled) {
		t.Fatalf("sqliteSample(cancelled) err = %v, want context.Canceled", err)
	}
}
