package kanban

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// TestTallyReadsABoardInAFolderOfAnyName verifies that Tally reads kanban databases in directories containing ?, #, or percent-encoded characters.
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
		t.Fatalf("Tally(%s) = (%+v, %v), want 2 tasks and %d events", file, found, ok, events)
	}
	// Non-board database files in the boards directory must be skipped.
	other := at
	other.Path = "boards/main/notes.db"
	if found, ok := (kept{}).Tally(t.Context(), other, file); ok || found != nil {
		t.Fatalf("Tally(non-board) = (%+v, %v), want nil, false", found, ok)
	}
}

// TestTallySkipsAFileWithoutEvents verifies that Tally skips databases missing the task_events table.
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
		t.Fatalf("Tally(missing task_events) = (%+v, %v), want nil, false", found, ok)
	}
}
