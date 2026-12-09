package kanban

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The tasks and task events of a board's file restored into a folder whose name holds ?, # or an escape are counted in that file, not in
// one cut short at the first of those characters, tasks first (upstream hermes_cli/backup_restore.py, _count_kanban_rows)
func TestTallyReadsABoardInAFolderOfAnyName(t *testing.T) {
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "kanban.db")
	uri, err := sqlitex.URI(file, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"CREATE TABLE tasks (id TEXT PRIMARY KEY)", "INSERT INTO tasks VALUES ('t_1'), ('t_2')",
		"CREATE TABLE task_events (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, kind TEXT NOT NULL)",
		"INSERT INTO task_events (task_id, kind) VALUES ('t_1', 'created'), ('t_2', 'created'), ('t_1', 'claimed')"} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("%s on %s failed: %v", statement, file, err)
		}
	}
	var events int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_events`).Scan(&events); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	at := backup.Kept{Path: "boards/main/kanban.db", Shared: true, Kind: backup.State, Database: true, Title: "Task boards"}
	found, ok := (kept{}).Tally(t.Context(), at, file)
	if !ok || len(found) != 2 || found[0].N != 2 || found[0].What != "tasks" || found[1].N != events || found[1].What != "events" {
		t.Fatalf("Tally of the board at %s = %+v %v; want 2 tasks and %d events", file, found, ok, events)
	}
	// Another file of the boards' folder is no board, so it is not counted
	other := at
	other.Path = "boards/main/notes.db"
	if found, ok := (kept{}).Tally(t.Context(), other, file); ok || found != nil {
		t.Fatalf("Tally of a file that is no board = %+v %v; want none", found, ok)
	}
}

// A board whose file lacks the events table is not counted at all, which never reads as a board that holds no tasks
func TestTallySkipsAFileWithoutEvents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "kanban.db")
	uri, err := sqlitex.URI(file, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"CREATE TABLE tasks (id TEXT PRIMARY KEY)", "INSERT INTO tasks VALUES ('t_1')"} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("%s on %s failed: %v", statement, file, err)
		}
	}
	db.Close()
	at := backup.Kept{Path: "boards/main/kanban.db", Shared: true, Kind: backup.State, Database: true, Title: "Task boards"}
	if found, ok := (kept{}).Tally(t.Context(), at, file); ok || found != nil {
		t.Fatalf("Tally of a board without events = %+v %v; want none", found, ok)
	}
}
