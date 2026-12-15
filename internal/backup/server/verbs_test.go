package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
)

func TestRestoreTextSeparatesPreservedLocalFilesAndRelinkedSentence(t *testing.T) {
	kept := []string{
		"shared/local.key: preserved local file",
		"shared/alias: linked as a copy",
	}
	_, wantRelinked := backup.Relinked(kept)
	if wantRelinked == "" {
		t.Fatal("expected non-empty Relinked sentence")
	}
	text := restoreText(backup.Outcome{
		Written: 2,
		Scope:   backup.Scope{Shared: true},
		Kept:    kept,
	})
	lines := strings.Split(text, "\n")
	if !slices.Contains(lines, "Preserved 1 local file.") {
		t.Fatalf("restore text missing preserved line:\n%s", text)
	}
	if !slices.Contains(lines, wantRelinked) {
		t.Fatalf("restore text missing relinked sentence as its own line:\n%s", text)
	}
}
