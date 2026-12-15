package app

import (
	"slices"
	"testing"

	checkpointsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// TestRestoreSummarySaysWhatChanged checks that the toast after a restore says the checkpoint was restored only when the restore changed
// files, says why when it changed nothing, and that the undo sentence names the safety checkpoint and the command for the path restored.
func TestRestoreSummarySaysWhatChanged(t *testing.T) {
	for _, tc := range []struct {
		response *checkpointsv1.RestoreResponse
		want     string
	}{
		{&checkpointsv1.RestoreResponse{Safety: "bbbb2222", Safe: true, Restored: []string{"a.txt"}}, "Restored checkpoint 3."},
		{&checkpointsv1.RestoreResponse{Safety: "bbbb2222", Deleted: []string{"a.txt", "b.txt"}},
			"Restored checkpoint 3 and removed 2 files not in that checkpoint."},
		{&checkpointsv1.RestoreResponse{Safe: true, KeptEdits: []string{"a.txt"}},
			"Nothing was restored from checkpoint 3 because you edited every file changed after it was saved."},
		{&checkpointsv1.RestoreResponse{File: "big.bin", KeptOversize: []string{"big.bin"}}, "Nothing was restored from checkpoint 3, so no file changed."},
		{&checkpointsv1.RestoreResponse{Safe: true}, "Nothing was restored because your files already match checkpoint 3."},
		{&checkpointsv1.RestoreResponse{Linked: []string{"sub/x.txt"}}, "Nothing was restored from checkpoint 3, so no file changed."},
		{&checkpointsv1.RestoreResponse{Safe: true, KeptEdits: []string{"a.txt"}, Linked: []string{"sub/x.txt"}},
			"Nothing was restored from checkpoint 3, so no file changed."},
	} {
		if got := summary(tc.response, "3"); got != tc.want {
			t.Fatalf("summary = %q, want %q", got, tc.want)
		}
	}
	if got, want := undoing(&checkpointsv1.RestoreResponse{Safety: "bbbb2222", File: "src/a.txt"}),
		"Checkpoint bbbb2222 saved your files before this rollback. Run /rollback bbbb2222 src/a.txt to undo it."; got != want {
		t.Fatalf("undoing = %q, want %q", got, want)
	}
	if got, want := undoing(&checkpointsv1.RestoreResponse{Safety: "bbbb2222"}),
		"Checkpoint bbbb2222 saved your files before this rollback. Run /rollback bbbb2222 --all to undo it."; got != want {
		t.Fatalf("undoing = %q, want %q", got, want)
	}
}

// TestRestorePageListsRemovedAndLinkedPaths checks that the restore result page lists the files a restore removed and the paths it left
// because a link or junction is in the way, whether or not the restore changed anything.
func TestRestorePageListsRemovedAndLinkedPaths(t *testing.T) {
	r := &rollback{kit: &tui.Kit{Env: &cards.Env{Theme: theme.Plain()}}}
	lines := r.report(&checkpointsv1.RestoreResponse{Safety: "bbbb2222", Deleted: []string{"extra.txt"}, Linked: []string{"sub/x.txt"}}, "3")
	for _, want := range []string{"extra.txt", "sub/x.txt"} {
		if !slices.Contains(lines, want) {
			t.Fatalf("report = %q, want %s listed", lines, want)
		}
	}
	lines = r.report(&checkpointsv1.RestoreResponse{Linked: []string{"sub/x.txt"}}, "3")
	if !slices.Contains(lines, "sub/x.txt") || !slices.Contains(lines, "Nothing was restored from checkpoint 3, so no file changed.") {
		t.Fatalf("report = %q, want the restore that changed nothing to say so and list sub/x.txt", lines)
	}
}
