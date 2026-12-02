package skills

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// An extra skill folder the settings name by a reference is read from the folder the variable names, and told as the settings write it
func TestExternalFoldersAreToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: skillsconfig.Key, Title: "Skills", Settings: []config.Setting{
		{Key: skillsconfig.ExternalDirs, Title: "Folders", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	shared, plain := filepath.Join(dir, "shared"), filepath.Join(dir, "plain")
	for _, folder := range []string{shared, plain} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ICEBATH_TEST_SKILLS", shared)
	if err := cfg.Set(skillsconfig.ExternalDirs, []any{"${ICEBATH_TEST_SKILLS}", plain}); err != nil {
		t.Fatal(err)
	}
	s := &Scope{registry: &Registry{}, Config: cfg}
	folders, told := s.ExternalWritten()
	want := []string{fsx.Resolved(shared), fsx.Resolved(plain)}
	if !slices.Equal(folders, want) || !slices.Equal(s.External(), want) {
		t.Fatalf("the folders read are %v", folders)
	}
	if !slices.Equal(told, []string{"${ICEBATH_TEST_SKILLS}", want[1]}) {
		t.Fatalf("the folders are told as %v", told)
	}
}
