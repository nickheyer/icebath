package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// restoredNoteOf writes records to the restore log in a fresh settings folder and returns the note a session in project gets on its
// next turn.
func restoredNoteOf(t *testing.T, project string, records ...checkpoints.Restore) string {
	t.Helper()
	settings := t.TempDir()
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settings, "restores.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(settings)
	t.Cleanup(func() { cfg.Close() })
	a := newTestAgent(t, nil, nil)
	a.tools = new(tools.Registry)
	return a.restoredNote(&run{}, cfg, &sessionsv1.Session{Directory: project})
}

// Another session learns which files a whole-project restore removed, by their full path, beside the line saying every file was
// restored.
func TestRestoredNoteNamesTheFilesAWholeProjectRestoreRemoved(t *testing.T) {
	project := fsx.Written(t.TempDir())
	note := restoredNoteOf(t, project, checkpoints.Restore{Folder: project, To: "abc1234", Deleted: []string{"gone.txt", "docs/old.md"},
		At: time.Now()})
	for _, want := range []string{
		"Every file in " + project + " was restored to checkpoint abc1234.",
		"These files were removed because the checkpoint does not hold them: " + filepath.Join(project, "gone.txt") + " and " +
			filepath.Join(project, "docs", "old.md") + ".",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want it to say %q", note, want)
		}
	}
}

// A file restore names what it removed, and a safe restore names a removed file once, as removed rather than restored.
func TestRestoredNoteNamesRemovedFilesOnceForFileAndSafeRestores(t *testing.T) {
	project := fsx.Written(t.TempDir())
	note := restoredNoteOf(t, project,
		checkpoints.Restore{Folder: project, To: "abc1234", File: "src", Deleted: []string{"src/gone.go"}, At: time.Now()},
		checkpoints.Restore{Folder: project, To: "def5678", Files: []string{"kept.txt", "lost.txt"}, Deleted: []string{"lost.txt"}, At: time.Now()})
	for _, want := range []string{
		"These files were restored to checkpoint abc1234: " + filepath.Join(project, "src") + ".",
		"These files were removed because the checkpoint does not hold them: " + filepath.Join(project, "src", "gone.go") + ".",
		"These files were restored to checkpoint def5678: " + filepath.Join(project, "kept.txt") + ".",
		"These files were removed because the checkpoint does not hold them: " + filepath.Join(project, "lost.txt") + ".",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want it to say %q", note, want)
		}
	}
	if strings.Contains(note, "Every file") {
		t.Errorf("note = %q, want no whole-project line for file and safe restores", note)
	}
}

// Another session learns which files a restore skipped under a link so it does not treat them as restored.
func TestRestoredNoteNamesTheFilesARestoreLeftBelowALink(t *testing.T) {
	project := fsx.Written(t.TempDir())
	note := restoredNoteOf(t, project, checkpoints.Restore{Folder: project, To: "abc1234", Linked: []string{"link/new.txt"}, At: time.Now()})
	for _, want := range []string{
		"Every file in " + project + " was restored to checkpoint abc1234.",
		"These files were skipped because a symlink, junction, or mount point sits at or above them: " +
			filepath.Join(project, "link", "new.txt") + ".",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note = %q, want it to say %q", note, want)
		}
	}
}
