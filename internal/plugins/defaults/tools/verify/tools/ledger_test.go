package tools

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The ledger file of a profile whose folder lies in a folder whose name holds ?, # or an escape is made and shaped where it is, and SQLite
// makes no file cut short at the first of those characters
func TestTheLedgerOpensInAFolderOfAnyName(t *testing.T) {
	ctx := t.Context()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ledgerFile)
	want, err := sqlitex.Declare(ctx, schema...)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openLedger(ctx, path, want)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	own, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	var version int
	if err := own.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("the ledger at %s records the schema version %d, %v; want %d", path, version, err, schemaVersion)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}
