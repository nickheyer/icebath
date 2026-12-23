package tools

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Verify that opening a ledger in a directory containing '?', '#', or '%20' creates the database at the full path without truncating at '#'.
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
		t.Fatalf("schema_version at %s = %d (err=%v), want %d", path, version, err, schemaVersion)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite created a truncated file before '#'")
	}
}

// TestChatSurfacesAreTheOnesNoBuiltInSurfaceClaims verifies that local frontends and the built-in surfaces tracked without their plugins
// never count as chat platforms, in any letter case or padding, and that another surface does.
func TestChatSurfacesAreTheOnesNoBuiltInSurfaceClaims(t *testing.T) {
	l := &Ledger{}
	for surface, chat := range map[string]bool{"tui": false, "cron": false, " Kanban ": false, "msgraph_webhook": false, "platform-a": true} {
		if got := l.chat(surface); got != chat {
			t.Errorf("chat(%q) = %v, want %v", surface, got, chat)
		}
	}
}
