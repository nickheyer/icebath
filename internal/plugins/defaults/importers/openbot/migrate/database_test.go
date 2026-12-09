package migrate

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// OpenBot's database is read from its private copy when the folder of temporary files has a name holding ?, # or an escape: the copy in
// that folder is opened, and not a file cut short at the first of those characters
func TestReadDatabaseReadsItsCopyInAFolderOfAnyName(t *testing.T) {
	home, folder := t.TempDir(), t.TempDir()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	odd := filepath.Join(parent, name)
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(filepath.Join(folder, database), "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE projection_agents (agent_id TEXT, agent_json TEXT, sort_order INTEGER)`,
		`INSERT INTO projection_agents VALUES ('a1', '{"name": "Scout", "title": "Finder", "description": "Finds things."}', 0)`,
		`CREATE TABLE projection_agent_memories (agent_id TEXT, text TEXT, created_at INTEGER)`,
		`INSERT INTO projection_agent_memories VALUES ('a1', 'Likes tea.', 1)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("%s failed: %v", statement, err)
		}
	}
	db.Close()
	// The private copy is made in the folder of temporary files
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, odd)
	}
	got, err := readDatabase(t.Context(), folder, home)
	if err != nil {
		t.Fatalf("reading OpenBot's database through a copy in %s failed: %v", odd, err)
	}
	if len(got.bots) != 1 || got.bots[0].Name != "Scout" || got.bots[0].Title != "Finder" || got.bots[0].Instructions != "Finds things." ||
		!slices.Equal(got.bots[0].Memories, []string{"Likes tea."}) {
		t.Fatalf("OpenBot's database read as %+v; want the agent Scout with its memory", got.bots)
	}
	if left, err := os.ReadDir(odd); err != nil || len(left) != 0 {
		t.Fatalf("the folder of temporary files holds %v, %v; want the copy gone", left, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}
