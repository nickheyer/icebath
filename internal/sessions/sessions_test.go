package sessions

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

// TestStorageNamedAsWritten verifies that missing storage errors report unexpanded ${NAME} references rather than resolved values.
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
		t.Fatalf("missing storage error = %v, want unexpanded variable reference", err)
	}
	if err := cfg.Set(sessionsconfig.Store, "${ICEBATH_TEST_NOWHERE}"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Registry{}).Of(cfg); err == nil || !strings.Contains(err.Error(), "ICEBATH_TEST_NOWHERE is not set") {
		t.Fatalf("unset storage variable error = %v", err)
	}
}

// TestFiledAsksTheProjects verifies Filed delegation between nested and host registries and standalone registry behavior.
func TestFiledAsksTheProjects(t *testing.T) {
	host := &Sessions{}
	nested := &Registry{}
	host.Register(nested)
	for _, r := range []*Registry{&host.Registry, nested} {
		if !r.Filed("kept") || !r.Filed("archived") {
			t.Fatal("expected Filed to return true before a project checker is registered")
		}
	}
	nested.Filing(func(project string) bool { return project == "kept" })
	if nested.filed != nil || host.Registry.filed == nil {
		t.Fatal("nested registry stored filed predicate instead of delegating to host")
	}
	for _, r := range []*Registry{&host.Registry, nested} {
		if !r.Filed("kept") || r.Filed("archived") {
			t.Fatalf("Filed(kept)=%v, Filed(archived)=%v, want true, false", r.Filed("kept"), r.Filed("archived"))
		}
	}
	alone := &Registry{}
	alone.Filing(func(project string) bool { return project == "own" })
	if !alone.Filed("own") || alone.Filed("kept") {
		t.Fatal("standalone registry did not use its own filed predicate")
	}
}

// TestTerminalClean verifies terminal identifiers keep only filename-safe characters and are capped at 120 bytes.
func TestTerminalClean(t *testing.T) {
	for raw, want := range map[string]string{
		"tty-dev/pts/3":          "tty-dev-pts-3",
		"tmux_pane-%1 main":      "tmux_pane--1-main",
		strings.Repeat("x", 130): strings.Repeat("x", 120),
	} {
		if got := clean(raw); got != want {
			t.Errorf("clean(%q) = %q, want %q", raw, got, want)
		}
	}
}
