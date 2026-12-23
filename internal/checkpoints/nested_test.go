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

func makeNestedRepo(t *testing.T, wd, rel string) {
	t.Helper()
	dir := filepath.Join(wd, filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := machine()
	env["GIT_AUTHOR_NAME"] = "Test User"
	env["GIT_AUTHOR_EMAIL"] = "test@example.invalid"
	env["GIT_COMMITTER_NAME"] = "Test User"
	env["GIT_COMMITTER_EMAIL"] = "test@example.invalid"
	for _, args := range [][]string{
		{"init", "-q"},
		{"commit", "--allow-empty", "-m", "one"},
	} {
		res, err := git.Run(t.Context(), dir, env, time.Minute, nil, args...)
		if err != nil || res.Code != 0 {
			t.Fatalf("git %v in %s failed: err=%v stdout=%s stderr=%s", args, dir, err, res.Stdout, res.Stderr)
		}
	}
	put(t, filepath.Join(dir, "inner.txt"), "nested content")
}

func setupWithNestedRepo(t *testing.T) (*Store, string, string) {
	t.Helper()
	s, wd := fresh(t)
	makeNestedRepo(t, wd, "vendor/lib")
	put(t, filepath.Join(wd, "a.txt"), "one")
	put(t, filepath.Join(wd, "src", "kept.go"), "package src\n")
	one := checkpoint(t, s, wd, "first")
	list := s.List(t.Context(), wd)
	if len(list) == 0 || !strings.HasSuffix(list[0].Reason, ", excluding nested git repository vendor/lib") {
		t.Fatalf("checkpoint reason = %q, want nested git repository suffix", list[0].Reason)
	}
	return s, wd, one
}

func TestFileRestoreBesideANestedRepositoryRemovesANewFile(t *testing.T) {
	s, wd, one := setupWithNestedRepo(t)
	newFile := filepath.Join(wd, "new.txt")
	put(t, newFile, "extra")

	restored, err := s.Restore(wd, one, "new.txt", false)
	if err != nil {
		t.Fatalf("Restore(new.txt): %v", err)
	}
	if !slices.Equal(restored.Deleted, []string{"new.txt"}) {
		t.Fatalf("Deleted = %v, want [new.txt]", restored.Deleted)
	}
	if restored.Safety == "" {
		t.Fatal("expected non-empty Safety checkpoint")
	}
	if _, err := os.Lstat(newFile); !os.IsNotExist(err) {
		t.Fatalf("new.txt still exists: %v", err)
	}
	holding(t, filepath.Join(wd, "vendor", "lib", "inner.txt"), "nested content")
}

func TestFolderRestoreBesideANestedRepository(t *testing.T) {
	s, wd, one := setupWithNestedRepo(t)
	put(t, filepath.Join(wd, "src", "kept.go"), "changed\n")
	put(t, filepath.Join(wd, "src", "new.go"), "new\n")

	restored, err := s.Restore(wd, one, "src", false)
	if err != nil {
		t.Fatalf("Restore(src): %v", err)
	}
	holding(t, filepath.Join(wd, "src", "kept.go"), "package src\n")
	if !slices.Equal(restored.Deleted, []string{"src/new.go"}) {
		t.Fatalf("Deleted = %v, want [src/new.go]", restored.Deleted)
	}
	holding(t, filepath.Join(wd, "vendor", "lib", "inner.txt"), "nested content")
}

func TestRestoreIntoANestedRepositoryIsRefused(t *testing.T) {
	s, wd, one := setupWithNestedRepo(t)
	put(t, filepath.Join(wd, "a.txt"), "edited")
	beforeCount := len(s.List(t.Context(), wd))

	wantPrefix := "Nothing was restored because the checkpoint does not include files inside the nested git repository vendor/lib."
	for _, target := range []string{"", "vendor", "vendor/lib", "vendor/lib/inner.txt", "."} {
		_, err := s.Restore(wd, one, target, false)
		if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Errorf("Restore(%q) = %v, want prefix %q", target, err, wantPrefix)
		}
		holding(t, filepath.Join(wd, "a.txt"), "edited")
		if after := len(s.List(t.Context(), wd)); after != beforeCount {
			t.Errorf("Restore(%q) took a safety checkpoint (%d -> %d)", target, beforeCount, after)
		}
	}

	// With a second nested repository, whole-project refusal names both in sorted order.
	makeNestedRepo(t, wd, "tools/kit")
	two := checkpoint(t, s, wd, "second")
	_, err := s.Restore(wd, two, "", false)
	wantBoth := "Nothing was restored because the checkpoint does not include files inside the nested git repositories tools/kit and vendor/lib."
	if err == nil || !strings.HasPrefix(err.Error(), wantBoth) {
		t.Fatalf("Restore with two nested repos = %v, want prefix %q", err, wantBoth)
	}
}

func TestRestoreOfAPathNowhereBesideANestedRepository(t *testing.T) {
	s, wd, one := setupWithNestedRepo(t)
	_, err := s.Restore(wd, one, "missing.txt", false)
	if err == nil || err.Error() != "Checkpoint does not contain missing.txt." {
		t.Fatalf("Restore(missing.txt) = %v, want \"Checkpoint does not contain missing.txt.\"", err)
	}
}

func TestRestoreNamesThePathFromTheProject(t *testing.T) {
	s, wd, one := func() (*Store, string, string) {
		s, wd := fresh(t)
		put(t, filepath.Join(wd, "src", "a.go"), "original")
		return s, wd, checkpoint(t, s, wd, "one")
	}()
	for _, expr := range []string{"../project/src", "./src/"} {
		put(t, filepath.Join(wd, "src", "a.go"), "changed")
		if _, err := s.Restore(wd, one, expr, false); err != nil {
			t.Fatalf("Restore(%q): %v", expr, err)
		}
		holding(t, filepath.Join(wd, "src", "a.go"), "original")
	}
}

func TestWithinAndPathsAround(t *testing.T) {
	wd := filepath.Join(t.TempDir(), "project")
	for _, tc := range []struct {
		file, want string
	}{
		{"../project/src", "src"},
		{"./src/", "src"},
		{".", "."},
	} {
		if got := within(wd, tc.file); got != tc.want {
			t.Errorf("within(%q, %q) = %q, want %q", wd, tc.file, got, tc.want)
		}
	}

	exact := names(false)
	exact.add("vendor/lib")
	for _, rel := range []string{"vendor", "vendor/lib", "vendor/lib/x", "."} {
		if got := exact.around(rel); !slices.Equal(got, []string{"vendor/lib"}) {
			t.Errorf("exact.around(%q) = %v, want [vendor/lib]", rel, got)
		}
	}
	for _, rel := range []string{"vendor/library", "src", "Vendor/LIB/x"} {
		if got := exact.around(rel); len(got) != 0 {
			t.Errorf("exact.around(%q) = %v, want empty", rel, got)
		}
	}

	folded := names(true)
	folded.add("vendor/lib")
	if got := folded.around("Vendor/LIB/x"); !slices.Equal(got, []string{"vendor/lib"}) {
		t.Errorf("folded.around(Vendor/LIB/x) = %v, want [vendor/lib]", got)
	}
}
