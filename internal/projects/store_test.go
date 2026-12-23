package projects

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Verify Filed matches unarchived projects case-insensitively and returns false when projects.json is unreadable.
func TestFiledNamesOnlyAKeptProject(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if _, err := p.change(t.Context(), func(projects []Project) ([]Project, error) {
		return append(projects, Project{ID: "p-kept", Slug: "kept", Name: "Kept", Folders: []Folder{{Path: t.TempDir()}}},
			Project{ID: "p-shelved", Slug: "shelved", Name: "Shelved", Folders: []Folder{{Path: t.TempDir()}}, Archived: true}), nil
	}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"p-kept": true, "P-KEPT": true, "p-shelved": false, "p-gone": false, "": false} {
		if got := p.Filed(id); got != want {
			t.Errorf("Filed(%q) = %v, want %v", id, got, want)
		}
	}
	if err := os.WriteFile(p.path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p.Filed("p-kept") {
		t.Error("Filed returned true for unreadable projects.json")
	}
}
