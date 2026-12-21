package slash

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

// TestPetSizeTakesOnlyANumberInRange checks that /pet size saves a number within the pet's scale bounds and refuses anything else,
// including "nan", which parses as a number that compares false against both bounds.
func TestPetSizeTakesOnlyANumberInRange(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	petconfig.Register(cfg, generation.New(cfg))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	c := commands{store: store.New(cfg), changes: hooks.NewChanges()}
	size := func() float64 {
		value, _ := cfg.Get(petconfig.Size).(float64)
		return value
	}
	if _, err := c.pet(t.Context(), &slash.Call{Argument: "size 1.5", Config: cfg}); err != nil || size() != 1.5 {
		t.Fatalf("/pet size 1.5 = (err %v), size %v, want 1.5 saved", err, size())
	}
	for _, typed := range []string{"nan", "NaN", "inf", "-inf", "big", "0", "100"} {
		said, err := c.pet(t.Context(), &slash.Call{Argument: "size " + typed, Config: cfg})
		if err == nil {
			t.Errorf("/pet size %s = %q, want it refused", typed, said)
		}
		if got := size(); got != 1.5 || math.IsNaN(got) {
			t.Errorf("/pet size %s left size %v, want 1.5 kept", typed, got)
		}
	}
	if pet.MinScale > 1.5 || pet.MaxScale < 1.5 {
		t.Fatalf("1.5 is outside the pet scale range %v to %v, so this test needs another in-range size", pet.MinScale, pet.MaxScale)
	}
}
