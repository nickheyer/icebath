package notes

import (
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// A session reviews what to remember on its own by default, as upstream's background_review is on: the switch the review's tick reads is
// on, and the turns between reviews are a number that starts one, so a new profile reviews its memory every so many turns without a
// setting changed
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
		t.Fatalf("the switch of automatic memory reviews is %+v (registered: %v), want on by default", setting, ok)
	}
	if !cfg.GetBool(enabled) {
		t.Fatal("a new profile does not review its memory on its own")
	}
	if every := cfg.GetInt(memoryconfig.NudgeInterval); every != 10 {
		t.Fatalf("a review starts every %d turns, want 10", every)
	}
}
