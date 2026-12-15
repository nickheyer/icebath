package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// said records the lines a job writes.
type said struct{ lines []string }

func (s *said) Line(text string, _ tui.Tone)      { s.lines = append(s.lines, text) }
func (s *said) Status(string)                     {}
func (s *said) Table([]render.Column, [][]string) {}
func (s *said) Markdown(text string)              { s.lines = append(s.lines, text) }
func (s *said) Facts([]render.Fact)               {}

// A restore summary lists each parked file with where it belongs, where it is staged and how to place it, drawn without the control
// sequences an untrusted archive can put in a member name, and marks the job as needing attention.
func TestRestoredListsParkedFilesAndHowToPlaceThem(t *testing.T) {
	reason := "No feature uses this path. Move the file into place manually if you trust the backup source."
	done := &backupv1.Done{Written: 2, Parked: []*backupv1.Parked{
		{Path: "/home/user-a/.bashrc", Staged: "/data/restored-outside/backup-a/outside/home/.bashrc", Reason: reason},
		{Path: "/home/user-a/\x1b[2Jnotes", Staged: "/data/restored-outside/backup-a/outside/home/\x1b[2Jnotes", Reason: reason},
	}}
	out := &said{}
	var outcome tui.Outcome
	restored(out, done, &outcome)
	want := []string{
		"Restored 2 files.",
		backup.Staging(2),
		"  /home/user-a/.bashrc is staged at /data/restored-outside/backup-a/outside/home/.bashrc. " + reason,
		"  /home/user-a/notes is staged at /data/restored-outside/backup-a/outside/home/notes. " + reason,
	}
	if strings.Join(out.lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("restore summary = %q, want %q", out.lines, want)
	}
	if !outcome.Problems {
		t.Error("a restore that parked files did not mark the job as needing attention")
	}
}

func TestRestoredSeparatesKeptLocalFilesAndRelinkedSentence(t *testing.T) {
	kept := []string{
		"shared/local.key: preserved local file",
		"shared/alias: linked as a copy",
	}
	_, wantRelinked := backup.Relinked(kept)
	if wantRelinked == "" {
		t.Fatal("expected non-empty Relinked sentence")
	}
	done := &backupv1.Done{Written: 2, Kept: kept}
	out := &said{}
	var outcome tui.Outcome
	restored(out, done, &outcome)
	if !slices.Contains(out.lines, "Kept 1 local file.") {
		t.Fatalf("restore lines missing kept line: %q", out.lines)
	}
	if !slices.Contains(out.lines, wantRelinked) {
		t.Fatalf("restore lines missing relinked sentence on its own line: %q", out.lines)
	}
}
