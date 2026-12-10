package board

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// testBoards creates a Boards instance backed by a temporary directory.
func testBoards(t *testing.T) *Boards {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	kanbanconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return New(cfg, nil, nil, nil, nil)
}

// oddFolder creates a directory containing URI-reserved characters (#, %20, and ? on non-Windows).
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

// rowsIn counts rows in table from a read-only SQLite connection.
func rowsIn(t *testing.T, path, table string) int {
	t.Helper()
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("failed to count rows in %s (%s): %v", table, path, err)
	}
	return n
}

// TestAStoreKeepsItsFileInAFolderOfAnyName verifies store open, write, and reopen in directories with URI-special characters.
func TestAStoreKeepsItsFileInAFolderOfAnyName(t *testing.T) {
	ctx := t.Context()
	b := testBoards(t)
	dir := oddFolder(t)
	folder := filepath.Join(dir, "main")
	s, err := b.openStore(ctx, "main", folder)
	if err != nil {
		t.Fatal(err)
	}
	err = s.write(ctx, func(w *tx) error {
		_, err := w.Exec(`INSERT INTO tasks (id, title, status, created_at) VALUES ('t_1', 'A task', ?, ?)`, Ready, w.now.Unix())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	s, err = b.openStore(ctx, "main", folder)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var tasks int
	if err := s.db.Load().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&tasks); err != nil || tasks != 1 {
		t.Fatalf("reopened board task count = %d, err = %v; want 1, nil", tasks, err)
	}
	path := filepath.Join(folder, "kanban.db")
	if n := rowsIn(t, path, "tasks"); n != 1 {
		t.Fatalf("%s task count = %d; want 1", path, n)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("SQLite truncated database path at #")
	}
}
