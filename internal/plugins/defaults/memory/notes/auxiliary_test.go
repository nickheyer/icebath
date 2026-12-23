package notes

import (
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Verifies that automatic memory reviews are enabled by default for new profiles.
func TestMemoryReviewsStartOnTheirOwnByDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	providers := provider.New(cfg)
	helpers := auxiliary.New(cfg, &providers.Registry, models.New(cfg, &providers.Registry), nil)
	registerAuxiliary(&helpers.Registry, &tools.New(cfg, nil).Registry)
	memoryconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	enabled := auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(memoryconfig.ReviewEnabled)
	if _, setting, ok := cfg.Setting(enabled); !ok || setting.Default != true {
		t.Fatalf("automatic memory review setting = %+v (registered: %v), want default true", setting, ok)
	}
	if !cfg.GetBool(enabled) {
		t.Fatal("expected automatic memory reviews enabled on a new profile")
	}
	if every := cfg.GetInt(memoryconfig.NudgeInterval); every != 10 {
		t.Fatalf("review interval = %d turns, want 10", every)
	}
}
