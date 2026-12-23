package migrate

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// TestReadDatabaseReadsItsCopyInAFolderOfAnyName verifies that copying openbot.db works even when the temp directory path contains
// SQLite URI special characters (?, #, or percent escapes).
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
	// Copy the database into the temp directory containing special URI characters.
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, odd)
	}
	got, err := readDatabase(t.Context(), folder, home)
	if err != nil {
		t.Fatalf("readDatabase with temp dir %q failed: %v", odd, err)
	}
	if len(got.bots) != 1 || got.bots[0].Name != "Scout" || got.bots[0].Title != "Finder" || got.bots[0].Instructions != "Finds things." ||
		!slices.Equal(got.bots[0].Memories, []string{"Likes tea."}) {
		t.Fatalf("unexpected bots: %+v", got.bots)
	}
	if left, err := os.ReadDir(odd); err != nil || len(left) != 0 {
		t.Fatalf("temp directory not cleaned up: %v, err=%v", left, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite truncated temp path at # and created a stray file")
	}
}
