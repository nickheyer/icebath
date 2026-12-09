package sessions

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

// Storage the settings name by a reference to a variable is refused naming it as written, never the variable's value
func TestStorageNamedAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_TEST_STORE", "a-store-never-said")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: sessionsconfig.Key, Title: "Sessions", Settings: []config.Setting{
		{Key: sessionsconfig.Store, Title: "Storage", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(sessionsconfig.Store, "${ICEBATH_TEST_STORE}"); err != nil {
		t.Fatal(err)
	}
	_, err := (&Registry{}).Of(cfg)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_STORE}") || strings.Contains(err.Error(), "never-said") {
		t.Fatalf("storage that is not there is refused with %v", err)
	}
	if err := cfg.Set(sessionsconfig.Store, "${ICEBATH_TEST_NOWHERE}"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Registry{}).Of(cfg); err == nil || !strings.Contains(err.Error(), "ICEBATH_TEST_NOWHERE is not set") {
		t.Fatalf("storage whose variable is not set is refused with %v", err)
	}
}

// A project counts as filed until the host passes on the function that knows the projects, and from then on that function answers, for
// the host's own registry and for a registry nested in it alike. A nested registry hands the function to the host's own registry, and a
// registry in no host keeps the function it is given
func TestFiledAsksTheProjects(t *testing.T) {
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	for _, r := range []*Registry{&host.Registry, nested} {
		if !r.Filed("kept") || !r.Filed("archived") {
			t.Fatal("a project is not filed before the host knows the projects")
		}
	}
	nested.Filing(func(project string) bool { return project == "kept" })
	if nested.filed != nil || host.Registry.filed == nil {
		t.Fatal("the nested registry kept the function instead of the host's own registry")
	}
	for _, r := range []*Registry{&host.Registry, nested} {
		if !r.Filed("kept") || r.Filed("archived") {
			t.Fatalf("with the projects known, kept reads %v and archived %v, want true and false", r.Filed("kept"), r.Filed("archived"))
		}
	}
	alone := &Registry{}
	alone.Filing(func(project string) bool { return project == "own" })
	if !alone.Filed("own") || alone.Filed("kept") {
		t.Fatal("a registry in no host does not answer with its own function")
	}
}
