package config_test

import (
	"path/filepath"
	"strconv"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
)

// kitSizes maps config backdrop size names to brand sizes.
var kitSizes = map[string]brand.Size{appconfig.SizeLarge: brand.Large, appconfig.SizeMedium: brand.Medium, appconfig.SizeSmall: brand.Small}

// Verify backdrop settings, Theme sub-section placement, brand size parity, and empty vs default persistence.
func TestPicturesOfTheBackdropAreSettingsOfTheTheme(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)
	pictures := appconfig.Backdrops()
	if len(pictures) != 6 {
		t.Fatalf("Backdrops() returned %d entries, want 6", len(pictures))
	}
	sizes := appconfig.Sizes()
	if len(sizes) != len(brand.Sizes()) {
		t.Fatalf("Sizes() len = %d, brand.Sizes() len = %d", len(sizes), len(brand.Sizes()))
	}
	for i, name := range sizes {
		if size, ok := kitSizes[name]; !ok || size != brand.Sizes()[i] {
			t.Errorf("Sizes()[%d] = %s, does not match brand.Sizes()[%d]", i, name, i)
		}
	}
	if appconfig.PictureOwn != brand.Own || appconfig.PictureNone != brand.None {
		t.Fatalf("backdrop constants = (%q, %q), want (%q, %q)", appconfig.PictureOwn, appconfig.PictureNone, brand.Own,
			brand.None)
	}
	for key, picture := range pictures {
		slot := brand.Slot{Logo: picture.Logo, Size: kitSizes[picture.Size]}
		section, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("missing setting %s", key)
		}
		if section.Into != appconfig.Theme || section.Menu() {
			t.Errorf("%s section = %+v, want Into=%q and non-menu", key, section, appconfig.Theme)
		}
		if setting.Default != brand.Default(slot) || setting.Picks != appconfig.PickPicture || setting.Advanced || setting.Help != "" {
			t.Errorf("%s is %+v", key, setting)
		}
		when := "Used in smaller windows."
		if cols, rows := slot.Size.Room(); cols > 0 {
			when = "Used when the window fits " + strconv.Itoa(cols) + " by " + strconv.Itoa(rows) + " cells."
		}
		if setting.About != when {
			t.Errorf("%s.About = %q, want %q", key, setting.About, when)
		}
	}
	for key, want := range map[string]appconfig.Backdrop{
		"theme.large.art":   {Size: appconfig.SizeLarge},
		"theme.medium.logo": {Logo: true, Size: appconfig.SizeMedium},
		"theme.small.art":   {Size: appconfig.SizeSmall},
	} {
		if got, ok := pictures[key]; !ok || got != want {
			t.Errorf("Backdrops()[%q] = %+v, want %+v", key, got, want)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	art := appconfig.BackdropKey(appconfig.Backdrop{Size: appconfig.SizeLarge})
	if got := cfg.GetString(art); got != brand.Own {
		t.Fatalf("default large art = %q, want %q", got, brand.Own)
	}
	if err := cfg.Set(art, brand.None); err != nil {
		t.Fatal(err)
	}
	_, setting, _ := cfg.Setting(art)
	if source, _ := cfg.Source(setting); cfg.GetString(art) != brand.None || source != config.FromFile {
		t.Fatalf("cleared large art = (%q, %v), want (%q, %v)", cfg.GetString(art), source, brand.None, config.FromFile)
	}
	if err := cfg.Set(art, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(art); got != brand.Own {
		t.Fatalf("reset large art = %q, want %q", got, brand.Own)
	}
}
