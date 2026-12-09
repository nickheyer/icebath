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

// Boards on the settings of a fresh icebath folder, with no hooks, runner, worktrees or projects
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

// Rows of the table in the database at the path, read on a connection of its own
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
		t.Fatalf("the rows of %s in %s can't be counted: %v", table, path, err)
	}
	return n
}

// A board whose folder lies in a folder of such a name keeps its tasks in its own file, made, written, examined as it opens again and read
// there, and SQLite makes no file cut short at the first of those characters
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
		t.Fatalf("the board opened again reads %d tasks, %v; want 1", tasks, err)
	}
	path := filepath.Join(folder, "kanban.db")
	if n := rowsIn(t, path, "tasks"); n != 1 {
		t.Fatalf("the file %s holds %d tasks; want the one written", path, n)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}
