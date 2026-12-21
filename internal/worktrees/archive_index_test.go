package worktrees

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAnArchiveHoldsALinkChangedInTheSecondTheIndexRecordedIt archives a worktree whose link was staged and then pointed elsewhere, at a
// target of the same length, within the second its index was written, and checks the archive holds the link as it points when the
// archive is taken. Git tells such a link from an unchanged one only by the time of the index it reads, so the archive's copy of the
// worktree's index has to keep that time; the archive re-reads every regular file from disk, but not links. The repository compares
// only sizes and whole seconds, as git does for a link on Windows, where it keeps no inode number, and wherever a link made again takes
// the inode number of the one it replaces, as on ext4.
func TestAnArchiveHoldsALinkChangedInTheSecondTheIndexRecordedIt(t *testing.T) {
	for range 8 {
		s := newScratch(t)
		s.git("config", "core.checkStat", "minimal")
		s.point("refs/heads/review", s.commit("base", "", time.Hour))
		tree := filepath.Join(t.TempDir(), "review")
		s.git("worktree", "add", "--quiet", tree, "review")
		link := filepath.Join(tree, "link")
		// Starts at the beginning of a second, so the link is staged, its index written and the link changed within it.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 10*time.Millisecond)))
		began := time.Now()
		if err := os.Symlink("old", link); err != nil {
			t.Skipf("links are unavailable here: %v", err)
		}
		s.gitIn(tree, "add", "link")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("new", link); err != nil {
			t.Fatal(err)
		}
		if now := time.Now(); now.Unix() != began.Unix() {
			continue
		}
		// Archives in a later second, by which a copy of the index that took the time it was made at is younger than the link.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 10*time.Millisecond)))
		archive, err := Snapshot(s.dir, tree, "review", 0)
		if err != nil {
			t.Fatal(err)
		}
		if target := s.git("cat-file", "blob", archive.Sha+":link"); target != "new" {
			t.Fatalf("the archive holds the link pointing at %q, want %q, where it points now", target, "new")
		}
		return
	}
	t.Skip("this computer did not stage and change a link within one second in eight tries")
}
