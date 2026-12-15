package checkpoints

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRestoreLeavesJunctionsAndWhatTheyReachAlone snapshots a project holding a junction to a folder outside it, checks that the
// snapshot holds nothing below the junction, then restores an edited file and checks that the restore runs, puts the file back and
// leaves the junction and the file it reaches as they were.
func TestRestoreLeavesJunctionsAndWhatTheyReachAlone(t *testing.T) {
	s, wd := fresh(t)
	elsewhere := filepath.Join(filepath.Dir(wd), "elsewhere")
	put(t, filepath.Join(elsewhere, "far.txt"), "far")
	bridge := filepath.Join(wd, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", bridge, elsewhere).CombinedOutput(); err != nil {
		t.Skipf("junctions are unavailable here: %v: %s", err, out)
	}
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "with a junction")
	ok, listing, errs := s.git(wd, step{}, "ls-tree", "-r", "--name-only", sha)
	if !ok {
		t.Fatalf("ls-tree: %s", errs)
	}
	if strings.Contains(listing, "junction/") {
		t.Fatalf("the checkpoint holds files below the junction: %q", listing)
	}
	put(t, filepath.Join(wd, "a.txt"), "edited")
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	holding(t, filepath.Join(elsewhere, "far.txt"), "far")
	if info, err := os.Lstat(bridge); err != nil || info.Mode().Type() != fs.ModeIrregular {
		t.Fatalf("the junction is gone or changed: %v, %v", info, err)
	}
}

// TestRestoreLeavesPathsBelowAJunctionAndRestoresTheRest snapshots a project whose folder sub held sub/x.txt, replaces the folder with a
// junction to a folder outside the project holding its own x.txt, edits another file, and checks that a full restore puts the other
// file back, leaves the junction and the file it reaches as they were, and reports sub/x.txt as left because of the junction.
func TestRestoreLeavesPathsBelowAJunctionAndRestoresTheRest(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "sub", "x.txt"), "checkpoint")
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "sub is a folder")
	elsewhere := filepath.Join(filepath.Dir(wd), "elsewhere")
	put(t, filepath.Join(elsewhere, "x.txt"), "far")
	if err := os.RemoveAll(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(wd, "sub")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", bridge, elsewhere).CombinedOutput(); err != nil {
		t.Skipf("junctions are unavailable here: %v: %s", err, out)
	}
	put(t, filepath.Join(wd, "a.txt"), "edited")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	holding(t, filepath.Join(elsewhere, "x.txt"), "far")
	if info, err := os.Lstat(bridge); err != nil || info.Mode().Type() != fs.ModeIrregular {
		t.Fatalf("the junction is gone or changed: %v, %v", info, err)
	}
	if !slices.Equal(restored.Linked, []string{"sub/x.txt"}) || restored.Safety == "" {
		t.Fatalf("Linked = %q, Safety = %q, want sub/x.txt left because of the junction and a checkpoint to undo to", restored.Linked,
			restored.Safety)
	}
}

// TestRestoreLeavesPathsBelowABrokenJunction verifies that a dangling Windows junction (whose target directory was
// deleted) is still classified as a junction, landing in restored.Linked instead of obstructing the restore.
func TestRestoreLeavesPathsBelowABrokenJunction(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "sub", "x.txt"), "checkpoint")
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "sub is a folder")
	elsewhere := filepath.Join(filepath.Dir(wd), "vanished")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(wd, "sub")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", bridge, elsewhere).CombinedOutput(); err != nil {
		t.Skipf("junctions are unavailable here: %v: %s", err, out)
	}
	if err := os.Remove(elsewhere); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "a.txt"), "edited")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore with broken junction failed: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	if info, err := os.Lstat(bridge); err != nil || info.Mode().Type() != fs.ModeIrregular {
		t.Fatalf("broken junction changed or removed: %v, %v", info, err)
	}
	if !slices.Equal(restored.Linked, []string{"sub/x.txt"}) {
		t.Fatalf("Linked = %q, want [sub/x.txt]", restored.Linked)
	}
}
