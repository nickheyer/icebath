package config_test

import (
	"path/filepath"
	"strconv"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
)

// Kit size for each backdrop size that a setting key can contain
var kitSizes = map[string]brand.Size{appconfig.SizeLarge: brand.Large, appconfig.SizeMedium: brand.Medium, appconfig.SizeSmall: brand.Small}

// The art and the logo for each size are settings on the Theme page. Each starts with icebath's picture, except the art for the smallest
// size, which starts with no picture. A user can remove a picture, and that is stored apart from a return to the default. Every value
// this facet keeps for the kit matches the kit: the size list, the room for each size, and both picture words
func TestPicturesOfTheBackdropAreSettingsOfTheTheme(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)
	pictures := appconfig.Backdrops()
	if len(pictures) != 6 {
		t.Fatalf("%d backdrop pictures have a setting, want art and logo for three sizes", len(pictures))
	}
	sizes := appconfig.Sizes()
	if len(sizes) != len(brand.Sizes()) {
		t.Fatalf("the facet lists %d sizes and the kit %d", len(sizes), len(brand.Sizes()))
	}
	for i, name := range sizes {
		if size, ok := kitSizes[name]; !ok || size != brand.Sizes()[i] {
			t.Errorf("size %d is %s in the facet, and the kit has another size there", i, name)
		}
	}
	if appconfig.PictureOwn != brand.Own || appconfig.PictureNone != brand.None {
		t.Fatalf("the picture words are %q and %q, and the kit reads %q and %q", appconfig.PictureOwn, appconfig.PictureNone, brand.Own,
			brand.None)
	}
	for key, picture := range pictures {
		slot := brand.Slot{Logo: picture.Logo, Size: kitSizes[picture.Size]}
		section, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("%s is not a setting", key)
		}
		if section.Into != appconfig.Theme || section.Menu() {
			t.Errorf("%s is listed in %+v, want it on the Theme page", key, section)
		}
		if setting.Default != brand.Default(slot) || setting.Picks != appconfig.PickPicture || setting.Advanced || setting.Help != "" {
			t.Errorf("%s is %+v", key, setting)
		}
		when := "Used in smaller windows."
		if cols, rows := slot.Size.Room(); cols > 0 {
			when = "Used when the window fits " + strconv.Itoa(cols) + " by " + strconv.Itoa(rows) + " cells."
		}
		if setting.About != when {
			t.Errorf("%s says %q, and the kit gives that size the room in %q", key, setting.About, when)
		}
	}
	for key, want := range map[string]appconfig.Backdrop{
		"theme.large.art":   {Size: appconfig.SizeLarge},
		"theme.medium.logo": {Logo: true, Size: appconfig.SizeMedium},
		"theme.small.art":   {Size: appconfig.SizeSmall},
	} {
		if got, ok := pictures[key]; !ok || got != want {
			t.Errorf("%s keeps the picture %+v, want %+v", key, got, want)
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
		t.Fatalf("large windows have the art %q with nothing set, want icebath's picture", got)
	}
	if err := cfg.Set(art, brand.None); err != nil {
		t.Fatal(err)
	}
	_, setting, _ := cfg.Setting(art)
	if source, _ := cfg.Source(setting); cfg.GetString(art) != brand.None || source != config.FromFile {
		t.Fatalf("large windows have the art %q from %v after it was removed, want the art removed in the settings file", cfg.GetString(art),
			source)
	}
	if err := cfg.Set(art, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(art); got != brand.Own {
		t.Fatalf("large windows have the art %q after the default came back, want icebath's picture", got)
	}
}
