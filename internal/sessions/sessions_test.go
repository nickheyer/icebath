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
