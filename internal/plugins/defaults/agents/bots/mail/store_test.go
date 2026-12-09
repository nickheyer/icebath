package mail

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A folder whose name holds the characters a URI gives a meaning of its own: ?, # and an escape, with ? left out on Windows, which allows
// no ? in a name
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

// A store of the bots on settings kept in a folder of such a name, its file opened, made and readied, then closed. The folder of the
// settings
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

// The file of the bots in a folder of such a name is made and readied where it is, and SQLite makes no file cut short at the first of those
// characters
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
		t.Fatalf("the file %s has the application id %d, %v; want the bots' %d", s.Path(), id, err, application)
	}
	if err := db.QueryRow(`SELECT value FROM meta WHERE name = 'icebath'`).Scan(&icebath); err != nil || icebath == "" {
		t.Fatalf("the file %s keeps no id of this icebath: %q, %v", s.Path(), icebath, err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}
