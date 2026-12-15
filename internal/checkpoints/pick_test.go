package checkpoints

import (
	"path/filepath"
	"strconv"
	"testing"
)

// TestPickTellsACheckpointNumberFromAnIDMadeOfDigits checks that a reference made of digits picks the checkpoint with that number
// only when it can be one, and is otherwise taken as the checkpoint ID it can be, so the ID a restore prints for undoing it works
// when it happens to hold no letter.
func TestPickTellsACheckpointNumberFromAnIDMadeOfDigits(t *testing.T) {
	hashes := make([]string, 20)
	for i := range hashes {
		hashes[i] = "checkpoint-" + strconv.Itoa(i+1)
	}
	for _, c := range []struct {
		reference, want string
		refused         bool
	}{
		{reference: "3", want: "checkpoint-3"},
		{reference: "20", want: "checkpoint-20"},
		{reference: "1_0", want: "checkpoint-10"},
		{reference: "40713926", want: "40713926"},
		{reference: "00000003", want: "00000003"},
		{reference: "0003", want: "0003"},
		{reference: "ab12cd34", want: "ab12cd34"},
		{reference: "21", refused: true},
		{reference: "0", refused: true},
		{reference: "003", refused: true},
	} {
		got, err := Pick(hashes, c.reference)
		if c.refused {
			if err == nil {
				t.Errorf("Pick(%q) = %q, want it refused as a number no checkpoint has", c.reference, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("Pick(%q) = %q, %v; want %q", c.reference, got, err, c.want)
		}
	}
}

// TestUndoIDOutlivesPruningAndCollection restores a checkpoint in a project at its checkpoint limit, takes another snapshot so the
// kept checkpoints are replayed as new commits, and collects garbage, which deletes the commit the restore named for undoing it. It
// checks that the ID the restore gave still restores the files as they were before it.
func TestUndoIDOutlivesPruningAndCollection(t *testing.T) {
	s, wd := fresh(t)
	s.snapshots = 2
	put(t, filepath.Join(wd, "a.txt"), "one")
	first := checkpoint(t, s, wd, "a.txt is one")
	put(t, filepath.Join(wd, "a.txt"), "two")
	restored, err := s.Restore(wd, first, "", false)
	if err != nil || restored.Safety == "" {
		t.Fatalf("Restore = %+v, %v; want a restore that names the checkpoint to undo it", restored, err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "one")
	put(t, filepath.Join(wd, "a.txt"), "three")
	checkpoint(t, s, wd, "a.txt is three")
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if ok, _, _ := s.git(wd, step{allowed: []int{128}}, "cat-file", "-t", restored.Safety); ok {
		t.Fatal("the commit the restore named is still in the store, so the test does not reach a collected one")
	}
	undone, err := s.Restore(wd, restored.Safety, "", false)
	if err != nil {
		t.Fatalf("Restore(%s): %v", restored.Safety, err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "two")
	if listed := s.Snapshots(t.Context(), wd); len(listed) == 0 || short(listed[len(listed)-1]) == restored.Safety {
		t.Fatalf("checkpoints = %q, want the replayed ones under new IDs", listed)
	}
	if undone.To == restored.Safety {
		t.Fatalf("To = %q, want the ID the checkpoint goes by since the replay", undone.To)
	}
}
