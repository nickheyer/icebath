package config_test

import (
	"path/filepath"
	"slices"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Verify backdrop settings, Theme sub-section placement, client scope, copy, and empty vs default persistence.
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
	wantSizes := []string{appconfig.SizeLarge, appconfig.SizeMedium, appconfig.SizeSmall}
	if got := appconfig.Sizes(); !slices.Equal(got, wantSizes) {
		t.Fatalf("Sizes() = %v, want %v", got, wantSizes)
	}
	if appconfig.PictureOwn != "icebath" || appconfig.PictureNone != "" {
		t.Fatalf("backdrop constants = (%q, %q), want (%q, %q)", appconfig.PictureOwn, appconfig.PictureNone, "icebath", "")
	}
	wantHelp := map[string]string{
		appconfig.SizeLarge:  "Shown when the terminal fits at least 112 columns and 21 rows.",
		appconfig.SizeMedium: "Shown when the terminal fits at least 72 columns and 14 rows.",
		appconfig.SizeSmall:  "Shown when the terminal is smaller than medium.",
	}
	for key, picture := range pictures {
		section, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("missing setting %s", key)
		}
		if section.Into != appconfig.Theme || section.Menu() {
			t.Errorf("%s section = %+v, want Into=%q and non-menu", key, section, appconfig.Theme)
		}
		if got := config.EffectiveClients(section, setting); !slices.Equal(got, []string{config.ClientTUI}) {
			t.Errorf("%s EffectiveClients = %v, want [%s]", key, got, config.ClientTUI)
		}
		if got := cfg.EffectiveScope(section, setting); got != config.ScopeClient {
			t.Errorf("%s EffectiveScope = %v, want ScopeClient", key, got)
		}
		if setting.Default != appconfig.BackdropDefault(picture) || setting.Picks != appconfig.PickPicture || setting.Advanced {
			t.Errorf("%s is %+v", key, setting)
		}
		if setting.Help != wantHelp[picture.Size] {
			t.Errorf("%s.Help = %q, want %q", key, setting.Help, wantHelp[picture.Size])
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
	if got := cfg.GetString(art); got != appconfig.PictureOwn {
		t.Fatalf("default large art = %q, want %q", got, appconfig.PictureOwn)
	}
	if err := cfg.Set(art, appconfig.PictureNone); err != nil {
		t.Fatal(err)
	}
	_, setting, _ := cfg.Setting(art)
	if source, _ := cfg.Source(setting); cfg.GetString(art) != appconfig.PictureNone || source != config.FromFile {
		t.Fatalf("cleared large art = (%q, %v), want (%q, %v)", cfg.GetString(art), source, appconfig.PictureNone, config.FromFile)
	}
	if err := cfg.Set(art, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(art); got != appconfig.PictureOwn {
		t.Fatalf("reset large art = %q, want %q", got, appconfig.PictureOwn)
	}
}
