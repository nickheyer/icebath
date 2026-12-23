package mail

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// oddFolder creates a directory with URI-reserved characters (?, #, and %20) in its name.
func oddFolder(t *testing.T) string {
	t.Helper()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// oddStore initializes and closes a bots store inside an oddFolder directory.
func oddStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := oddFolder(t)
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	s := New(cfg, nil)
	if _, err := s.Icebath(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// Verify that the bots store opens and initializes databases in paths containing URI-special characters.
func TestTheStoreOpensItsFileInAFolderOfAnyName(t *testing.T) {
	s, dir := oddStore(t)
	uri, err := sqlitex.URI(s.Path(), "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id int64
	var icebath string
	if err := db.QueryRow("PRAGMA application_id").Scan(&id); err != nil || id != application {
		t.Fatalf("database %s has application_id %d (err %v), want %d", s.Path(), id, err, application)
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE name = 'icebath'`).Scan(&icebath); err != nil || icebath == "" {
		t.Fatalf("database %s missing icebath instance ID: %q (err %v)", s.Path(), icebath, err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("SQLite created a truncated file before # in the path")
	}
}

// Verify that Shaped accepts 32 to 64 lowercase hex digits, and that Linkable and Clean accept relayed names of up to 64 characters only.
func TestDeliveryIDsAndRelayedRowsHaveTheirShapes(t *testing.T) {
	for id, want := range map[string]bool{
		strings.Repeat("a", 32): true, strings.Repeat("0", 64): true, strings.Repeat("a", 31): false, strings.Repeat("a", 65): false,
		strings.Repeat("A", 32): false,
	} {
		if got := Shaped(id); got != want {
			t.Errorf("Shaped(%q) = %v, want %v", id, got, want)
		}
	}
	for name, want := range map[string]bool{
		"conn-1": true, "a": true, strings.Repeat("b", 64): true, strings.Repeat("b", 65): false, "-lead": false, "two words": false,
	} {
		if got := Linkable(name); got != want {
			t.Errorf("Linkable(%q) = %v, want %v", name, got, want)
		}
	}
	clean, ok := Link{Connection: " c1 ", Profile: "work", Handle: "@helper"}.Clean()
	if !ok || clean.Connection != "c1" || clean.Handle != "helper" {
		t.Errorf("Clean = %+v, %v, want connection c1 and handle helper", clean, ok)
	}
	if _, ok := (Link{Connection: "c1", Profile: "work", Handle: "two words"}).Clean(); ok {
		t.Error("Clean accepted a handle with a space")
	}
}
