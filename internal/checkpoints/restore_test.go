package checkpoints

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// fresh returns an enabled store under a new folder and an empty project folder beside it.
func fresh(t *testing.T) (*Store, string) {
	t.Helper()
	if !git.Installed(machine()) {
		t.Fatal("Checkpoint restore tests need git on the PATH.")
	}
	root := fsx.Written(t.TempDir())
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	return &Store{base: filepath.Join(root, "checkpoints"), enabled: true, snapshots: 50, timeout: time.Minute}, project
}

// put writes text to path, creating the folders above it.
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// symlink makes link point at target, and skips the test where links cannot be made.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("links are unavailable here: %v", err)
	}
}

// linksRestored skips a test that needs git to check a link out as a link. On Windows the store's git can be set to check links out
// as plain files, when it could not make one as it set itself up.
func linksRestored(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("git can check links out as plain files on Windows")
	}
}

// pointsAt fails the test unless path is a link to target.
func pointsAt(t *testing.T, path, target string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is %v, want a link to %s", path, info.Mode().Type(), target)
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("%s points at %q (%v), want %q", path, got, err, target)
	}
}

// holding fails the test unless the file at path holds text.
func holding(t *testing.T, path, text string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
	if string(data) != text {
		t.Fatalf("%s holds %q, want %q", path, data, text)
	}
}

// checkpoint takes a snapshot of wd and fails the test when none is written.
func checkpoint(t *testing.T, s *Store, wd, reason string) string {
	t.Helper()
	sha := s.Take(t.Context(), wd, reason)
	if sha == "" {
		t.Fatalf("Take(%s) wrote no checkpoint", wd)
	}
	return sha
}

// TestRestoreNeverDeletesThroughALinkOutOfTheProject restores a checkpoint where sub links outside the project over a tree where sub
// is a real folder holding a file of the same name, and checks that the file outside survives and sub comes back as the link.
func TestRestoreNeverDeletesThroughALinkOutOfTheProject(t *testing.T) {
	linksRestored(t)
	s, wd := fresh(t)
	outside := filepath.Join(filepath.Dir(wd), "outside")
	put(t, filepath.Join(outside, "file"), "outside")
	put(t, filepath.Join(wd, "keep.txt"), "keep")
	symlink(t, "../outside", filepath.Join(wd, "sub"))
	sha := checkpoint(t, s, wd, "sub links outside")
	if err := os.Remove(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "sub", "file"), "inside")
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(outside, "file"), "outside")
	pointsAt(t, filepath.Join(wd, "sub"), "../outside")
}

// TestRestoreKeepsTheFileALinkedFolderPointsAt restores a checkpoint holding real/file and sub -> real over a tree where sub is a real
// folder holding sub/file, and checks that the restored real/file and the restored sub link both survive.
func TestRestoreKeepsTheFileALinkedFolderPointsAt(t *testing.T) {
	linksRestored(t)
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "real", "file"), "checkpoint")
	symlink(t, "real", filepath.Join(wd, "sub"))
	sha := checkpoint(t, s, wd, "sub links to real")
	if err := os.Remove(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "sub", "file"), "later")
	put(t, filepath.Join(wd, "real", "file"), "edited")
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "real", "file"), "checkpoint")
	pointsAt(t, filepath.Join(wd, "sub"), "real")
}

// TestRestoreOneFileKeepsTheLinkAboveIt restores link/new.txt, which reaches a file created after the checkpoint through an in-project
// link, and checks that neither the link nor the file it reaches is removed and that the path is reported as left as it is because a
// link sits above it.
func TestRestoreOneFileKeepsTheLinkAboveIt(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "realdir", "old.txt"), "old")
	symlink(t, "realdir", filepath.Join(wd, "link"))
	sha := checkpoint(t, s, wd, "link to realdir")
	put(t, filepath.Join(wd, "realdir", "new.txt"), "new")
	listed := s.Snapshots(t.Context(), wd)
	restored, err := s.Restore(wd, sha, "link/new.txt", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	pointsAt(t, filepath.Join(wd, "link"), "realdir")
	holding(t, filepath.Join(wd, "realdir", "new.txt"), "new")
	if !slices.Equal(restored.Linked, []string{"link/new.txt"}) || len(restored.FailedDeletes) != 0 {
		t.Fatalf("Linked = %q, FailedDeletes = %q, want link/new.txt left because of the link and no failed removal", restored.Linked,
			restored.FailedDeletes)
	}
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) || restored.Safety != "" {
		t.Fatalf("checkpoints = %q and Safety = %q after a restore that changed nothing, want %q as before and none", after,
			restored.Safety, listed)
	}
}

// TestRestoreRefusesToReplaceAFolderHoldingUnsavedFiles restores a checkpoint where sub is a link over a tree where sub is a real
// folder holding .env, which no snapshot saves, and checks that the restore refuses, changes nothing and takes back its safety
// snapshot, so the same checkpoint number still names the same checkpoint when the user tries again.
func TestRestoreRefusesToReplaceAFolderHoldingUnsavedFiles(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "real", "file"), "checkpoint")
	symlink(t, "real", filepath.Join(wd, "sub"))
	sha := checkpoint(t, s, wd, "sub links to real")
	if err := os.Remove(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "sub", ".env"), "TOKEN=synthetic")
	put(t, filepath.Join(wd, "real", "file"), "edited")
	listed := s.Snapshots(t.Context(), wd)
	_, err := s.Restore(wd, sha, "", false)
	if err == nil || !strings.Contains(err.Error(), "overwrite sub, which are not saved in any checkpoint") {
		t.Fatalf("Restore err = %v, want a refusal naming sub", err)
	}
	holding(t, filepath.Join(wd, "sub", ".env"), "TOKEN=synthetic")
	holding(t, filepath.Join(wd, "real", "file"), "edited")
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
		t.Fatalf("checkpoints after the refused restore = %q, want %q as before", after, listed)
	}
}

// TestRestoreMatchesNamesThatDifferOnlyInCase restores a checkpoint holding Makefile over a tree that holds makefile instead, on a
// filesystem that treats the two names as one, and checks that the restore runs and the file holds the checkpoint's content.
func TestRestoreMatchesNamesThatDifferOnlyInCase(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "Makefile"), "checkpoint")
	put(t, filepath.Join(wd, "keep.txt"), "keep")
	if !folds(wd) {
		t.Skip("this filesystem tells names apart by case")
	}
	sha := checkpoint(t, s, wd, "Makefile")
	if err := os.Remove(filepath.Join(wd, "Makefile")); err != nil {
		t.Fatal(err)
	}
	checkpoint(t, s, wd, "Makefile deleted")
	put(t, filepath.Join(wd, "makefile"), "later")
	checkpoint(t, s, wd, "makefile made")
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "Makefile"), "checkpoint")
}

// TestRestoreThatFailsPutsTheFilesBack restores a checkpoint over a tree where one file sits in a folder nobody may change, so the
// checkout fails after the removal pass deleted a file made since, and checks that every file is put back as it was, that the error
// says so and that the checkpoint list is as before.
func TestRestoreThatFailsPutsTheFilesBack(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folder permissions do not stop this account from writing")
	}
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	put(t, filepath.Join(wd, "locked", "x.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "before the edits")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	put(t, filepath.Join(wd, "locked", "x.txt"), "edited")
	put(t, filepath.Join(wd, "extra.txt"), "made later")
	locked := filepath.Join(wd, "locked")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	listed := s.Snapshots(t.Context(), wd)
	_, err := s.Restore(wd, sha, "", false)
	if err == nil || !strings.Contains(err.Error(), "Could not restore files") || !strings.Contains(err.Error(), "restored to their previous state") {
		t.Fatalf("Restore err = %v, want a failure saying the files were put back", err)
	}
	holding(t, filepath.Join(wd, "extra.txt"), "made later")
	holding(t, filepath.Join(wd, "a.txt"), "edited")
	holding(t, filepath.Join(wd, "locked", "x.txt"), "edited")
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
		t.Fatalf("checkpoints after the failed restore = %q, want %q as before", after, listed)
	}
}

// TestRestoreKeepsAFileTooLargeForCheckpoints restores a checkpoint over a file that has since grown past the size limit, which the
// safety snapshot cannot save, and checks that the file is kept and reported.
func TestRestoreKeepsAFileTooLargeForCheckpoints(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "big.bin"), "small")
	put(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "big.bin is small")
	large := string(bytes.Repeat([]byte("x"), 2<<20))
	put(t, filepath.Join(wd, "big.bin"), large)
	put(t, filepath.Join(wd, "keep.txt"), "edited")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "big.bin"), large)
	holding(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	if !slices.Contains(restored.Oversize, "big.bin") {
		t.Fatalf("Oversize = %q, want big.bin listed", restored.Oversize)
	}
}

// TestRestoreKeepsALargeFileNoCheckpointHolds restores a checkpoint over a tree holding a file over the size limit that no snapshot ever
// held, and checks that a full restore keeps the file and reports it while it restores the other files.
func TestRestoreKeepsALargeFileNoCheckpointHolds(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "before huge.bin")
	large := string(bytes.Repeat([]byte("x"), 2<<20))
	put(t, filepath.Join(wd, "huge.bin"), large)
	put(t, filepath.Join(wd, "keep.txt"), "edited")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "huge.bin"), large)
	holding(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	if !slices.Contains(restored.Oversize, "huge.bin") {
		t.Fatalf("Oversize = %q, want huge.bin listed", restored.Oversize)
	}
}

// TestSafeRestoreKeepsFilesTooLargeForCheckpoints lets the agent grow a checkpointed file past the size limit, write a new file over it
// and edit a small file, and checks that a safe restore keeps and reports both large files while it restores the small one.
func TestSafeRestoreKeepsFilesTooLargeForCheckpoints(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "big.bin"), "small")
	put(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "big.bin is small")
	large := string(bytes.Repeat([]byte("x"), 2<<20))
	for name, text := range map[string]string{"big.bin": large, "huge.bin": large, "keep.txt": "agent"} {
		put(t, filepath.Join(wd, name), text)
		s.Record(filepath.Join(wd, name))
	}
	restored, err := s.Restore(wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restored.Safe {
		t.Fatal("Restore ran without the agent write ledger, want a safe restore")
	}
	holding(t, filepath.Join(wd, "big.bin"), large)
	holding(t, filepath.Join(wd, "huge.bin"), large)
	holding(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	if !slices.Contains(restored.Oversize, "big.bin") || !slices.Contains(restored.Oversize, "huge.bin") ||
		!slices.Equal(restored.Files, []string{"keep.txt"}) {
		t.Fatalf("Oversize = %q, Files = %q, want both large files kept and keep.txt restored", restored.Oversize, restored.Files)
	}
}

// TestRestoreOneFileKeepsItWhenTooLargeForCheckpoints restores, one at a time, a checkpointed file that has since grown past the size
// limit and a file over the limit that no snapshot ever held, and checks that each is kept as it is and reported.
func TestRestoreOneFileKeepsItWhenTooLargeForCheckpoints(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "big.bin"), "small")
	put(t, filepath.Join(wd, "keep.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "big.bin is small")
	large := string(bytes.Repeat([]byte("x"), 2<<20))
	put(t, filepath.Join(wd, "big.bin"), large)
	put(t, filepath.Join(wd, "huge.bin"), large)
	listed := s.Snapshots(t.Context(), wd)
	for _, name := range []string{"big.bin", "huge.bin"} {
		restored, err := s.Restore(wd, sha, name, false)
		if err != nil {
			t.Fatalf("Restore(%s): %v", name, err)
		}
		holding(t, filepath.Join(wd, name), large)
		if !slices.Equal(restored.Oversize, []string{name}) {
			t.Fatalf("Restore(%s) Oversize = %q, want only %s", name, restored.Oversize, name)
		}
		// Nothing changed, so there is nothing to undo and the safety snapshot is taken back.
		if restored.Safety != "" {
			t.Fatalf("Restore(%s) Safety = %q, want none for a restore that changed nothing", name, restored.Safety)
		}
		if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
			t.Fatalf("checkpoints after Restore(%s) = %q, want %q as before", name, after, listed)
		}
	}
}

// described is what Go reports for an entry, with a chosen mode, standing in for what it reports for a Windows reparse point.
type described fs.FileMode

func (d described) Name() string       { return "entry" }
func (d described) Size() int64        { return 0 }
func (d described) Mode() fs.FileMode  { return fs.FileMode(d) }
func (d described) ModTime() time.Time { return time.Time{} }
func (d described) IsDir() bool        { return fs.FileMode(d).IsDir() }
func (d described) Sys() any           { return nil }

// TestReparsePointsAreClassifiedByWhatTheyLeadTo checks that a cloud-synced folder, which Go reports as an irregular folder, counts as a
// folder, that a cloud-synced file, reported as irregular, counts as a file, and that a junction, reported as irregular while it leads
// to a folder, and a link count as neither.
func TestReparsePointsAreClassifiedByWhatTheyLeadTo(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	put(t, file, "content")
	for _, entry := range []struct {
		name         string
		path         string
		mode         fs.FileMode
		folder, like bool
	}{
		{"a cloud-synced folder", dir, fs.ModeDir | fs.ModeIrregular, true, false},
		{"a cloud-synced file", file, fs.ModeIrregular, false, true},
		{"a junction", dir, fs.ModeIrregular, false, false},
		{"a link", file, fs.ModeSymlink, false, false},
		{"a folder", dir, fs.ModeDir, true, false},
		{"a file", file, 0, false, true},
	} {
		info := described(entry.mode)
		if got := folderInfo(info); got != entry.folder {
			t.Errorf("folderInfo(%s) = %v, want %v", entry.name, got, entry.folder)
		}
		if got := fileLike(entry.path, info); got != entry.like {
			t.Errorf("fileLike(%s) = %v, want %v", entry.name, got, entry.like)
		}
	}
}

// TestSafeRestoreKeepsALinkTheUserMadeOverARestoredFolder restores an agent-written sub/file after the user replaced the sub folder
// with a link, and checks that the safe restore keeps the link and reports sub/file as kept instead of replacing the link.
func TestSafeRestoreKeepsALinkTheUserMadeOverARestoredFolder(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "sub", "file"), "agent")
	put(t, filepath.Join(wd, "keep.txt"), "keep")
	sha := checkpoint(t, s, wd, "agent wrote sub/file")
	s.Record(filepath.Join(wd, "sub", "file"))
	if err := os.RemoveAll(filepath.Join(wd, "sub")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "elsewhere", "other.txt"), "user")
	symlink(t, "elsewhere", filepath.Join(wd, "sub"))
	listed := s.Snapshots(t.Context(), wd)
	restored, err := s.Restore(wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restored.Safe {
		t.Fatal("Restore ran without the agent write ledger, want a safe restore")
	}
	pointsAt(t, filepath.Join(wd, "sub"), "elsewhere")
	if !slices.Contains(restored.Edits, "sub/file") || len(restored.Files) != 0 {
		t.Fatalf("Edits = %q, Files = %q, want sub/file kept and nothing restored", restored.Edits, restored.Files)
	}
	// The restore changed nothing, so its safety snapshot is taken back and the checkpoint numbers stay as they were.
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
		t.Fatalf("checkpoints after a restore that changed nothing = %q, want %q as before", after, listed)
	}
	if restored.Safety != "" {
		t.Fatalf("Safety = %q, want none for a restore that changed nothing", restored.Safety)
	}
}

// TestSnapshotsAndRestoresClearAKilledGitsIndexLock leaves the lock file a git killed while it wrote the project's index leaves behind,
// and checks that the next snapshot is still taken, that a full restore still runs and that the lock file is gone.
func TestSnapshotsAndRestoresClearAKilledGitsIndexLock(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt as checkpointed")
	lock := s.index(hash(wd)) + ".lock"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "a.txt"), "edited")
	if later := checkpoint(t, s, wd, "a.txt edited"); later == sha {
		t.Fatal("Take returned the earlier checkpoint, want a new one for the edit")
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(wd, sha, "", false); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	if _, err := os.Lstat(lock); err == nil {
		t.Fatal("the index lock is still there")
	}
}

// TestDifferingNamesOnlyTheAskedFilesThatChanged edits one file of a checkpoint without changing its size, removes another, edits one
// more that is not asked about and leaves the last as it was, and checks that differing names exactly the edited and the removed file.
func TestDifferingNamesOnlyTheAskedFilesThatChanged(t *testing.T) {
	s, wd := fresh(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		put(t, filepath.Join(wd, name), "checkpoint")
	}
	sha := checkpoint(t, s, wd, "four files")
	put(t, filepath.Join(wd, "a.txt"), "Checkpoint")
	if err := os.Remove(filepath.Join(wd, "c.txt")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(wd, "d.txt"), "edited")
	got, err := s.differing(wd, sha, []string{"a.txt", "b.txt", "c.txt"}, false)
	if err != nil || !slices.Equal(got, []string{"a.txt", "c.txt"}) {
		t.Fatalf("differing = %q, %v; want [a.txt c.txt]", got, err)
	}
}

// TestFoldsIsJudgedOnTheProjectAlone gives the store's git core.ignorecase true and the project only names without letters at its top,
// and checks that folds looks further down for a name with letters and, on a filesystem that tells case apart, says the names do not
// fold; and that a project with no name with letters anywhere is judged not to fold.
func TestFoldsIsJudgedOnTheProjectAlone(t *testing.T) {
	s, wd := fresh(t)
	probe := filepath.Join(t.TempDir(), "probe-x")
	put(t, probe, "probe")
	if _, err := os.Lstat(filepath.Join(filepath.Dir(probe), "PROBE-X")); err == nil {
		t.Skip("this filesystem treats names that differ only in case as one")
	}
	put(t, filepath.Join(wd, "1", "a.txt"), "checkpoint")
	checkpoint(t, s, wd, "1/a.txt")
	if ok, _, errs := s.git(wd, step{}, "config", "core.ignorecase", "true"); !ok {
		t.Fatalf("git config: %s", errs)
	}
	if folds(wd) {
		t.Fatal("folds = true for a project on a filesystem that tells case apart, want false")
	}
	bare := filepath.Join(filepath.Dir(wd), "bare")
	put(t, filepath.Join(bare, "1", "2"), "no letters")
	if folds(bare) {
		t.Fatal("folds = true for a project with no name with letters, want false")
	}
}

// TestRestoreAcceptsLeadingDashAndColonNames verifies single-file restores succeed for literal filenames starting with - or :.
func TestRestoreAcceptsLeadingDashAndColonNames(t *testing.T) {
	s, wd := fresh(t)
	files := []string{"-x.txt"}
	if runtime.GOOS != "windows" {
		files = append(files, ":y.txt")
	} else if err := checkFile(":y.txt", wd); err != nil {
		t.Fatalf("checkFile(:y.txt) = %v, want nil", err)
	}
	for _, name := range files {
		put(t, filepath.Join(wd, name), "original "+name)
	}
	sha := checkpoint(t, s, wd, "special leading characters")
	for _, name := range files {
		put(t, filepath.Join(wd, name), "edited "+name)
	}
	for _, name := range files {
		if _, err := s.Restore(wd, sha, name, false); err != nil {
			t.Fatalf("Restore(%q): %v", name, err)
		}
		holding(t, filepath.Join(wd, name), "original "+name)
	}
}
