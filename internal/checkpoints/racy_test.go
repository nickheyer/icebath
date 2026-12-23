package checkpoints

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
)

// secondFrom waits for the next second to begin.
func secondFrom(now time.Time) {
	time.Sleep(time.Until(now.Truncate(time.Second).Add(time.Second + 10*time.Millisecond)))
}

// rewrittenInItsSecond returns a store and a project whose file sub/a.txt was checkpointed holding "one" and then rewritten to "two",
// the same size, within the second the checkpoint recorded it, with the checkpoint, the store's index as the checkpoint left it, and a
// second file, b.txt, that held "two" all along. It returns in a later second, by which a copy of the store's index that took the time
// it was made at is younger than the file. It skips the test on a computer too busy to checkpoint a file within a second.
func rewrittenInItsSecond(t *testing.T) (s *Store, wd, sha string, kept git.Index) {
	t.Helper()
	for range 8 {
		s, wd = fresh(t)
		put(t, filepath.Join(wd, "b.txt"), "two")
		secondFrom(time.Now())
		began := time.Now()
		put(t, filepath.Join(wd, "sub", "a.txt"), "one")
		sha = checkpoint(t, s, wd, "first")
		var err error
		if kept, err = git.ReadIndex(s.index(hash(wd))); err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(wd, "sub", "a.txt"), "two")
		if now := time.Now(); now.Unix() == began.Unix() {
			secondFrom(now)
			return s, wd, sha, kept
		}
	}
	t.Skip("this computer did not checkpoint and rewrite a file within one second in eight tries")
	return nil, "", "", git.Index{}
}

// TestAFileRewrittenInTheSecondItWasRecordedIsReadAgain checks that what the store does from a copy of its index still reads a file
// rewritten to the same size in the second a checkpoint recorded it: git tells such a file from an unchanged one only by the time of
// the index it reads, which a copy has to keep.
func TestAFileRewrittenInTheSecondItWasRecordedIsReadAgain(t *testing.T) {
	s, wd, sha, kept := rewrittenInItsSecond(t)

	t.Run("a mark holds what the file holds now", func(t *testing.T) {
		mark := s.Mark(t.Context(), wd)
		if mark.Tree == "" {
			t.Fatal("Mark returned no tree")
		}
		defer s.Discard(mark)
		held := func(path string) string {
			ok, name, errs := s.git(s.base, step{env: s.objectsIn(s.folder(mark))}, "rev-parse", mark.Tree+":"+path)
			if !ok {
				t.Fatalf("rev-parse %s:%s failed: %s", mark.Tree, path, errs)
			}
			return strings.TrimSpace(name)
		}
		if was, now := held("sub/a.txt"), held("b.txt"); was != now {
			t.Fatalf("the mark holds sub/a.txt as %s, want %s, the file as it reads now: it holds what the file held before", was, now)
		}
	})

	t.Run("the files changed since the checkpoint list it", func(t *testing.T) {
		if changed := s.changedFrom(wd, Baseline{Tree: sha}); !slices.Equal(changed, []string{"sub/a.txt"}) {
			t.Fatalf("changed since the checkpoint = %q, want sub/a.txt", changed)
		}
	})

	t.Run("a restore that failed puts the file back", func(t *testing.T) {
		// What a restore does once its checkout failed after it rewrote sub/a.txt: the index it saved before the checkout is put back,
		// and the files it wrote are checked out of the safety snapshot, which rewrites the ones the index says have changed.
		folder, err := os.OpenRoot(wd)
		if err != nil {
			t.Fatal(err)
		}
		defer folder.Close()
		saved := names(false)
		saved.add("sub/a.txt")
		saved.add("b.txt")
		if left := s.putBack(wd, folder, s.index(hash(wd)), &kept, sha, saved, names(false), []string{"sub/a.txt"}); len(left) != 0 {
			t.Fatalf("the files %q were not put back", left)
		}
		holding(t, filepath.Join(wd, "sub", "a.txt"), "one")
		holding(t, filepath.Join(wd, "b.txt"), "two")

		// A restore that could not read the index before its checkout has none to put back, and puts the files back all the same.
		put(t, filepath.Join(wd, "sub", "a.txt"), "two")
		if left := s.putBack(wd, folder, s.index(hash(wd)), nil, sha, saved, names(false), []string{"sub/a.txt"}); len(left) != 0 {
			t.Fatalf("with no index to put back, the files %q were not put back", left)
		}
		holding(t, filepath.Join(wd, "sub", "a.txt"), "one")
	})
}
