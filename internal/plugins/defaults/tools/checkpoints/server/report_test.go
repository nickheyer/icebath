package server

import (
	"slices"
	"strings"
	"testing"

	checkpointsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
)

// said reports whether any of lines contains text.
func said(lines []string, text string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, text) })
}

// TestReportNamesTheCheckpointThatUndoesARestore checks that a restore that changed files names the checkpoint holding the files as they
// were and the command that returns to it, for the whole project and for one file, and names the files it removed.
func TestReportNamesTheCheckpointThatUndoesARestore(t *testing.T) {
	lines := Report(&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", Reason: "before write_file", Safety: "bbbb2222",
		Deleted: []string{"extra.txt"}})
	for _, want := range []string{"Restored your files to checkpoint aaaa1111", "Checkpoint bbbb2222 saved your files before this rollback.",
		"Run /rollback bbbb2222 --all to undo it.", "Removed extra.txt (not in the checkpoint)."} {
		if !said(lines, want) {
			t.Fatalf("Report = %q, want a line saying %q", lines, want)
		}
	}
	lines = Report(&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", File: "src/a.txt", Safety: "bbbb2222"})
	if !said(lines, "Run /rollback bbbb2222 src/a.txt to undo it.") {
		t.Fatalf("Report = %q, want the undo command for src/a.txt alone", lines)
	}
}

// TestReportNamesPathsLeftBecauseOfALink checks that the paths a restore left as they are because a link, junction or mount point is
// in the way are named, whether the restore changed other files or nothing at all.
func TestReportNamesPathsLeftBecauseOfALink(t *testing.T) {
	want := "Skipped sub/x.txt because a symlink, junction, or mount point sits at or above them"
	for _, response := range []*checkpointsv1.RestoreResponse{
		{RestoredTo: "aaaa1111", Safety: "bbbb2222", Linked: []string{"sub/x.txt"}},
		{RestoredTo: "aaaa1111", Linked: []string{"sub/x.txt"}},
		{RestoredTo: "aaaa1111", Safe: true, KeptEdits: []string{"a.txt"}, Linked: []string{"sub/x.txt"}},
	} {
		if lines := Report(response); !said(lines, want) {
			t.Fatalf("Report = %q, want a line saying %q", lines, want)
		}
	}
}

// TestReportSaysWhenARestoreChangedNothing checks that a restore with no safety checkpoint is reported as changing nothing, with why,
// and never as restored or as having saved a checkpoint first.
func TestReportSaysWhenARestoreChangedNothing(t *testing.T) {
	for _, tc := range []struct {
		response *checkpointsv1.RestoreResponse
		want     string
	}{
		{&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", Safe: true, KeptEdits: []string{"a.txt"}},
			"Nothing was restored because you modified every affected file since checkpoint aaaa1111: a.txt."},
		{&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", File: "big.bin", KeptOversize: []string{"big.bin"}},
			"Nothing was restored from checkpoint aaaa1111, so no file changed."},
		{&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", Safe: true},
			"Nothing was restored because your files already match checkpoint aaaa1111."},
		{&checkpointsv1.RestoreResponse{RestoredTo: "aaaa1111", Linked: []string{"sub/x.txt"}},
			"Nothing was restored from checkpoint aaaa1111, so no file changed."},
	} {
		lines := Report(tc.response)
		if !said(lines, tc.want) {
			t.Fatalf("Report = %q, want a line saying %q", lines, tc.want)
		}
		if said(lines, "Restored ") || said(lines, "saved your files") {
			t.Fatalf("Report = %q claims a restore or a safety checkpoint for a restore that changed nothing", lines)
		}
	}
}
