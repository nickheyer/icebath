package config

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestJobFoldersRefusesARelativeFolderByName verifies that relative paths are rejected with a platform-appropriate
// example, while absolute and tilde paths are expanded, cleaned, and blank entries are skipped.
func TestJobFoldersRefusesARelativeFolderByName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	example, foreign := "/srv/project", `C:\work\project`
	if runtime.GOOS == "windows" {
		example, foreign = `C:\work\project`, "/srv/project"
	}
	for _, relative := range []string{"notes", filepath.Join("work", "notes")} {
		_, err := JobFolders([]string{relative})
		if err == nil {
			t.Fatalf("JobFolders(%q) accepted a relative folder", relative)
		}
		said := err.Error()
		want := "Writable folder " + relative + " must be an absolute path, such as " + example + " or a path starting with ~."
		if said != want {
			t.Errorf("JobFolders(%q) = %q, want %q", relative, said, want)
		}
		if strings.Contains(said, foreign) {
			t.Errorf("JobFolders(%q) included foreign OS example %s", relative, foreign)
		}
	}
	absolute := filepath.Join(home, "data", "..", "data")
	kept, err := JobFolders([]string{absolute, "  ", "~/reports"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(home, "data"), filepath.Join(home, "reports")}; !slices.Equal(kept, want) {
		t.Errorf("JobFolders = %v, want %v", kept, want)
	}
}
