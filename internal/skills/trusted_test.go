package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
)

// Verify trusted project entries preserve variable references across updates and display formatting.
func TestTrustedProjectsKeepReferences(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: skillsconfig.Key, Title: "Skills", Settings: []config.Setting{
		{Key: skillsconfig.TrustedProjectDirs, Title: "Trusted projects", Default: []string{}},
		{Key: skillsconfig.CreateDir, Title: "Create in", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	for _, folder := range []string{first, second} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ICEBATH_TEST_PROJECT", first)
	s := &Scope{registry: &Registry{}, Config: cfg}
	if err := s.KeepTrusted([]string{"${ICEBATH_TEST_PROJECT}"}); err != nil {
		t.Fatal(err)
	}
	if got := s.TrustedWritten(); !slices.Equal(got, []string{"${ICEBATH_TEST_PROJECT}"}) {
		t.Fatalf("TrustedWritten = %v", got)
	}
	if !s.Trusted(first) {
		t.Fatal("expanded variable directory is not trusted")
	}
	if _, err := s.SetTrusted(second, true); err != nil {
		t.Fatal(err)
	}
	if got := s.TrustedWritten(); len(got) != 2 || got[0] != "${ICEBATH_TEST_PROJECT}" {
		t.Fatalf("TrustedWritten after adding second project = %v", got)
	}
	// Missing variable-referenced directories report the raw reference rather than the expanded path.
	t.Setenv("ICEBATH_TEST_GONE", filepath.Join(dir, "never-said"))
	err := s.KeepTrusted([]string{"${ICEBATH_TEST_GONE}"})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_GONE}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("unexpected missing directory error: %v", err)
	}
	// CreateDisplay preserves variable references from config.
	t.Setenv("ICEBATH_TEST_CREATE", second)
	if err := cfg.Set(skillsconfig.CreateDir, "${ICEBATH_TEST_CREATE}"); err != nil {
		t.Fatal(err)
	}
	if got := s.CreateDisplay(); got != "${ICEBATH_TEST_CREATE}/" {
		t.Fatalf("CreateDisplay = %q, want %q", got, "${ICEBATH_TEST_CREATE}/")
	}
}
