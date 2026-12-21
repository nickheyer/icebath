package app

import (
	"path/filepath"
	"strconv"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
)

// TestBackdropConfigMatchesBrandSizes verifies parity between appconfig backdrop metadata, app slot mapping, and brand.Sizes dimensions.
func TestBackdropConfigMatchesBrandSizes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)

	sizes := appconfig.Sizes()
	if len(sizes) != len(brand.Sizes()) {
		t.Fatalf("Sizes() len = %d, brand.Sizes() len = %d", len(sizes), len(brand.Sizes()))
	}
	mapped := backdropSizes()
	for i, name := range sizes {
		if size, ok := mapped[name]; !ok || size != brand.Sizes()[i] {
			t.Errorf("Sizes()[%d] = %s, does not match brand.Sizes()[%d]", i, name, i)
		}
	}
	if appconfig.PictureOwn != brand.Own || appconfig.PictureNone != brand.None {
		t.Fatalf("backdrop constants = (%q, %q), want (%q, %q)", appconfig.PictureOwn, appconfig.PictureNone, brand.Own, brand.None)
	}
	for key, picture := range appconfig.Backdrops() {
		slot := slotOf(picture)
		_, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("missing setting %s", key)
		}
		if setting.Default != brand.Default(slot) {
			t.Errorf("%s.Default = %v, want %q", key, setting.Default, brand.Default(slot))
		}
		wantHelp := "Shown when the terminal is smaller than medium."
		if cols, rows := slot.Size.Room(); cols > 0 {
			wantHelp = "Shown when the terminal fits at least " + strconv.Itoa(cols) + " columns and " + strconv.Itoa(rows) + " rows."
		}
		if setting.Help != wantHelp {
			t.Errorf("%s.Help = %q, want %q", key, setting.Help, wantHelp)
		}
	}
}
