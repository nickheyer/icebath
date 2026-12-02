package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
)

// A trusted project the settings name by a reference to a variable is trusted as the folder the variable names, kept and shown as it is
// written, and a change of the others leaves its reference in place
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
		t.Fatalf("the trusted projects are written as %v", got)
	}
	if !s.Trusted(first) {
		t.Fatal("the folder the variable names is not trusted")
	}
	if _, err := s.SetTrusted(second, true); err != nil {
		t.Fatal(err)
	}
	if got := s.TrustedWritten(); len(got) != 2 || got[0] != "${ICEBATH_TEST_PROJECT}" {
		t.Fatalf("trusting another project left the trusted projects as %v", got)
	}
	// A folder a variable names that is not there is refused naming the reference
	t.Setenv("ICEBATH_TEST_GONE", filepath.Join(dir, "never-said"))
	err := s.KeepTrusted([]string{"${ICEBATH_TEST_GONE}"})
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_GONE}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("a folder that is not there is refused as %v", err)
	}
	// Where new skills are made is shown as the settings write it
	t.Setenv("ICEBATH_TEST_CREATE", second)
	if err := cfg.Set(skillsconfig.CreateDir, "${ICEBATH_TEST_CREATE}"); err != nil {
		t.Fatal(err)
	}
	if got := s.CreateDisplay(); got != "${ICEBATH_TEST_CREATE}/" {
		t.Fatalf("new skills are made in %q", got)
	}
}
