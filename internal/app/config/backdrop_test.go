package config_test

import (
	"path/filepath"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
)

// The art and the logo of each size are settings on the page of Theme, icebath's by default but for the art of the smallest size, which
// is none. One may be taken away, which is kept apart from putting its default back
func TestPicturesOfTheBackdropAreSettingsOfTheTheme(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)
	slots := appconfig.Backdrops()
	if len(slots) != 6 {
		t.Fatalf("%d pictures of the backdrop have a setting, want the art and the logo of three sizes", len(slots))
	}
	for key, slot := range slots {
		section, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("%s is no setting", key)
		}
		if section.Into != appconfig.Theme || section.Menu() {
			t.Errorf("%s is listed in %+v, want on the page of Theme", key, section)
		}
		if setting.Default != brand.Default(slot) || setting.Picks != appconfig.PickPicture || setting.Advanced || setting.Help != "" {
			t.Errorf("%s is %+v", key, setting)
		}
	}
	for key, slot := range map[string]brand.Slot{
		"theme.large.art":   {Size: brand.Large},
		"theme.medium.logo": {Logo: true, Size: brand.Medium},
		"theme.small.art":   {Size: brand.Small},
	} {
		if got, ok := slots[key]; !ok || got != slot {
			t.Errorf("%s is of the picture %+v, want %+v", key, got, slot)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	art := appconfig.BackdropKey(brand.Slot{Size: brand.Large})
	if got := cfg.GetString(art); got != brand.Own {
		t.Fatalf("the art of large windows is %q with nothing set, want icebath's", got)
	}
	if err := cfg.Set(art, brand.None); err != nil {
		t.Fatal(err)
	}
	_, setting, _ := cfg.Setting(art)
	if source, _ := cfg.Source(setting); cfg.GetString(art) != brand.None || source != config.FromFile {
		t.Fatalf("the art of large windows taken away is %q from %v, want none, kept in the settings file", cfg.GetString(art), source)
	}
	if err := cfg.Set(art, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(art); got != brand.Own {
		t.Fatalf("the art of large windows put back is %q, want icebath's", got)
	}
}
