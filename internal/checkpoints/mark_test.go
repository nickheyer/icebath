package checkpoints

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// marksLeft fails the test unless the marks folder of s holds exactly want folders.
func marksLeft(t *testing.T, s *Store, want int) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(s.marks())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != want {
		t.Fatalf("mark folders = %d, want %d", len(entries), want)
	}
	return entries
}

// TestMarkGivesUpOnceItsCallEnds holds the store lock the way another session's snapshot would and checks that a mark whose call ends
// meanwhile returns no tree right away instead of waiting out the lock.
func TestMarkGivesUpOnceItsCallEnds(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")
	release, err := lock(context.Background(), s.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if baseline := s.Mark(ctx, wd); baseline.Tree != "" {
		t.Fatalf("Mark = %q while the store was locked, want no tree", baseline.Tree)
	}
	if waited := time.Since(started); waited >= LockWait/2 {
		t.Fatalf("Mark waited %s for the store lock after its call ended", waited)
	}
}

// TestMarkedTreeOutlivesGarbageCollection marks the files, collects every object no snapshot reaches while the command runs, and checks
// that the command's change is still recorded against the mark and an earlier file is not, and that the mark's folder is gone afterward.
func TestMarkedTreeOutlivesGarbageCollection(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")
	put(t, filepath.Join(wd, "before.txt"), "made before the command")
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	put(t, filepath.Join(wd, "made.txt"), "made by the command")
	s.RecordSince(wd, baseline)
	ledger := s.ledger(hash(s.Project(wd)))
	if _, ok := ledger[filepath.Join(wd, "made.txt")]; !ok {
		t.Fatalf("ledger = %v, want made.txt recorded", ledger)
	}
	if _, ok := ledger[filepath.Join(wd, "before.txt")]; ok {
		t.Fatalf("ledger = %v, want before.txt left to the user", ledger)
	}
	marksLeft(t, s, 0)
}

// TestMarkKeepsTreesTheStoreHoldsAsGarbage takes back a restore's safety snapshot, so the store holds its tree as garbage, marks the
// same files, which leaves that tree to the store, collects garbage while the command runs, and checks that the command's change is
// still recorded against the mark.
func TestMarkKeepsTreesTheStoreHoldsAsGarbage(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "sub", "a.txt"), "one")
	sha := checkpoint(t, s, wd, "first")
	put(t, filepath.Join(wd, "sub", "a.txt"), "two")
	put(t, filepath.Join(wd, "big.bin"), string(bytes.Repeat([]byte("x"), 2<<20)))
	s.fileMB = 1
	// The restore of big.bin alone, which is too large for checkpoints, changes nothing, so it takes back the safety snapshot holding
	// sub/a.txt as "two".
	if restored, err := s.Restore(wd, sha, "big.bin", false); err != nil || restored.Safety != "" {
		t.Fatalf("Restore(big.bin) = %+v, %v; want a restore that changed nothing", restored, err)
	}
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	put(t, filepath.Join(wd, "sub", "made.txt"), "made by the command")
	s.RecordSince(wd, baseline)
	if _, ok := s.ledger(hash(s.Project(wd)))[filepath.Join(wd, "sub", "made.txt")]; !ok {
		t.Fatal("sub/made.txt is not recorded after garbage collection ran while the command did")
	}
}

// TestPruneSweepsOnlyMarksNothingNeeds leaves a mark folder from a process that ended a day ago, keeps the mark of a command still
// running in the background, prunes, and checks that only the stale folder is gone and that the background command is still recorded
// against its mark once it ends.
func TestPruneSweepsOnlyMarksNothingNeeds(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "before")
	checkpoint(t, s, wd, "before the command")
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	s.Keep(wd, baseline, "sess-1", "call-1")
	stale := filepath.Join(s.marks(), strconv.FormatInt(time.Now().Add(-2*markAge).UnixNano(), 10)+"-left")
	if err := os.MkdirAll(filepath.Join(stale, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("the stale mark folder is still there")
	}
	if left := marksLeft(t, s, 1); left[0].Name() != baseline.Mark {
		t.Fatalf("mark folder left = %s, want the background command's %s", left[0].Name(), baseline.Mark)
	}
	late := filepath.Join(wd, "late.txt")
	put(t, late, "late")
	s.Ended("sess-1", "call-1", func(string) bool { return false })
	if !recorded(s, wd, late) {
		t.Fatal("late.txt is not recorded after the background command ended")
	}
	marksLeft(t, s, 0)
}

// TestMarkOutlivesTheSnapshotItWasTakenFrom marks a project nothing changed in since its last snapshot, so the mark's tree and every
// file below it are objects of the store that only that snapshot reaches, keeps the mark for a command running in the background,
// takes snapshots until that one is dropped, and collects garbage. It checks that what the command wrote is still recorded when it
// ends, and that the collection left no ref of its own behind. The mark's folder is dated an hour ahead of every object in the store,
// standing in for time passing between the snapshot and the mark, so no rule that goes by dates keeps those objects.
func TestMarkOutlivesTheSnapshotItWasTakenFrom(t *testing.T) {
	s, wd := fresh(t)
	s.snapshots = 2
	put(t, filepath.Join(wd, "a.txt"), "one")
	put(t, filepath.Join(wd, "sub", "b.txt"), "kept")
	checkpoint(t, s, wd, "first")
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	_, random, _ := strings.Cut(baseline.Mark, "-")
	later := strconv.FormatInt(time.Now().Add(time.Hour).UnixNano(), 10) + "-" + random
	if err := os.Rename(filepath.Join(s.marks(), baseline.Mark), filepath.Join(s.marks(), later)); err != nil {
		t.Fatal(err)
	}
	baseline.Mark = later
	s.Keep(wd, baseline, "sess-1", "call-1")
	for _, text := range []string{"two", "three", "four"} {
		put(t, filepath.Join(wd, "a.txt"), text)
		checkpoint(t, s, wd, "a.txt is "+text)
	}
	if !s.pending() {
		t.Fatal("no garbage collection is pending after the first snapshot was dropped")
	}
	if _, err := s.Prune(PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if s.pending() {
		t.Fatal("the garbage collection did not run")
	}
	if ok, refs, _ := s.git(s.base, step{}, "for-each-ref", "--format=%(refname)", markRefs); !ok || refs != "" {
		t.Fatalf("refs left for marks after the collection = %q, want none", refs)
	}
	late := filepath.Join(wd, "late.txt")
	put(t, late, "late")
	s.Ended("sess-1", "call-1", func(string) bool { return false })
	if !recorded(s, wd, late) || !recorded(s, wd, filepath.Join(wd, "a.txt")) {
		t.Fatal("what the background command changed is not recorded after garbage collection ran while it did")
	}
	if recorded(s, wd, filepath.Join(wd, "sub", "b.txt")) {
		t.Fatal("sub/b.txt is recorded, though nothing changed it since the mark")
	}
	marksLeft(t, s, 0)
}

// TestCollectionKeepsTheStoresCopyOfWhatAMarkAlsoHolds marks a project with a new file, which only the mark's folder holds, then
// snapshots the same file so the store holds it too, collects garbage twice so the store's copy is packed and repacked, and checks
// that the snapshot can still be restored once the mark is gone, so no collection run while a mark holds an object leaves the store
// without its own copy.
func TestCollectionKeepsTheStoresCopyOfWhatAMarkAlsoHolds(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")
	put(t, filepath.Join(wd, "new.txt"), "held by the mark and by the store")
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	sha := checkpoint(t, s, wd, "with new.txt")
	for range 2 {
		if err := s.reclaim(); err != nil {
			t.Fatalf("reclaim: %v", err)
		}
	}
	s.Discard(baseline)
	if err := os.Remove(filepath.Join(wd, "new.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "new.txt"), "held by the mark and by the store")
}

func TestMarkIsTakenWhenTheProjectIndexNamesCollectedFiles(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")
	staged := filepath.Join(wd, "staged.txt")
	put(t, staged, "staged")
	if ok, _, errs := s.git(wd, step{index: s.index(hash(wd))}, "add", "-A"); !ok {
		t.Fatalf("git add -A failed: %s", errs)
	}
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree when the project index named a collected blob")
	}
	made := filepath.Join(wd, "made.txt")
	put(t, made, "made")
	s.RecordSince(wd, baseline)
	if !recorded(s, wd, made) {
		t.Fatal("made.txt is not recorded after RecordSince")
	}
	if recorded(s, wd, staged) {
		t.Fatal("staged.txt was unexpectedly recorded as agent-written")
	}
}

func TestCollectionSkipsAMarkItCannotReadAndKeepsTheOthers(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "sub", "a.txt"), "one")
	put(t, filepath.Join(wd, "b.txt"), "one")
	checkpoint(t, s, wd, "first")

	put(t, filepath.Join(wd, "sub", "a.txt"), "two")
	broken := s.Mark(t.Context(), wd)
	if broken.Tree == "" {
		t.Fatal("Mark(broken) returned no tree")
	}
	put(t, filepath.Join(wd, "b.txt"), "two")
	whole := s.Mark(t.Context(), wd)
	if whole.Tree == "" {
		t.Fatal("Mark(whole) returned no tree")
	}

	brokenFolder := filepath.Join(s.marks(), broken.Mark)
	ok, subTree, errs := s.git(s.base, step{env: s.objectsIn(brokenFolder)}, "rev-parse", broken.Tree+":sub")
	subTree = strings.TrimSpace(subTree)
	if !ok || len(subTree) < 40 {
		t.Fatalf("rev-parse %s:sub failed: ok=%v out=%q err=%s", broken.Tree, ok, subTree, errs)
	}
	if err := os.Remove(filepath.Join(brokenFolder, "objects", subTree[:2], subTree[2:])); err != nil {
		t.Fatal(err)
	}
	s.markPending()
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim with damaged mark failed: %v", err)
	}
	if s.pending() {
		t.Fatal("collection remained pending after reclaim")
	}
	late := filepath.Join(wd, "late.txt")
	put(t, late, "late")
	s.RecordSince(wd, whole)
	if !recorded(s, wd, late) {
		t.Fatal("late.txt is not recorded against the intact mark after reclaim")
	}

	// A mark folder whose tree file names a nonexistent zero SHA also does not block collection.
	zeros := filepath.Join(s.marks(), strconv.FormatInt(time.Now().UnixNano(), 10)+"-zeros")
	if err := os.MkdirAll(filepath.Join(zeros, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(zeros, treeFile), strings.Repeat("0", 40)+"\n")
	s.markPending()
	if err := s.reclaim(); err != nil {
		t.Fatalf("reclaim with zero-SHA mark failed: %v", err)
	}
}

func TestMarksOfAStoreThatIsGoneAreRemovedNotArchived(t *testing.T) {
	s, wd := fresh(t)
	leftMark := filepath.Join(s.base, marksDir, "1-left", "objects")
	if err := os.MkdirAll(leftMark, 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(s.base, "stray.txt"), "stray")

	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")

	if _, err := os.Lstat(filepath.Join(s.base, marksDir, "1-left")); !os.IsNotExist(err) {
		t.Fatalf("stale mark folder still exists: %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(s.base, "legacy-*", marksDir)); err != nil || len(matches) != 0 {
		t.Fatalf("marks folder was archived into legacy: %v, %v", matches, err)
	}
	if matches, err := filepath.Glob(filepath.Join(s.base, "legacy-*", "stray.txt")); err != nil || len(matches) != 1 {
		t.Fatalf("stray file was not archived into legacy: %v, %v", matches, err)
	}
}
