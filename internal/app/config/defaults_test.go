package config_test

import (
	"slices"
	"testing"

	acpconfig "github.com/nickheyer/icebath/v2/internal/acp/config"
	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// The style is a Theme setting. Theme is its own area in the settings menu, kept once for every profile and listed among this app's areas
// right after General. General and the sections folded into it do not include the style, and the only section this app folds into General
// is its keyboard
func TestTheStyleIsASettingOfTheTheme(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)
	for _, register := range []func(*config.Config){serverconfig.Register, apiconfig.Register, acpconfig.Register, packagesconfig.Register,
		launchconfig.Register} {
		register(cfg)
	}
	profileconfig.Register(cfg, nil)
	section, setting, ok := cfg.Setting(appconfig.Style)
	if !ok || section.Key != appconfig.Theme {
		t.Fatalf("the style setting is in section %q", section.Key)
	}
	if setting.Title != "Style" || setting.Picks != appconfig.PickStyle || setting.Slash != "style" ||
		setting.Default != stylefile.DefaultName {
		t.Fatalf("the style is %+v", setting)
	}
	if section.Title != "Theme" || section.Group != config.GroupApp || !section.Global || !section.Menu() || section.Parent != "" {
		t.Fatalf("Theme is %+v", section)
	}
	// The areas of this app in the order the settings menu lists them
	var areas []config.Section
	for _, at := range config.Listed(cfg.Sections()) {
		if at.Menu() && at.Group == config.GroupApp {
			areas = append(areas, at)
		}
		held := slices.ContainsFunc(at.Settings, func(kept config.Setting) bool { return kept.Key == appconfig.Style })
		if (at.Key == config.GeneralKey || at.Into == config.GeneralKey) && held {
			t.Errorf("%s holds the style", at.Title)
		}
	}
	general := slices.IndexFunc(areas, func(area config.Section) bool { return area.Key == config.GeneralKey })
	if general < 0 || general+1 >= len(areas) || areas[general+1].Key != appconfig.Theme {
		t.Fatalf("the areas of this app are listed as %v", titles(areas))
	}
	for i := 1; i < len(areas); i++ {
		if areas[i].Order == areas[i-1].Order {
			t.Errorf("%s and %s are both at %d", areas[i-1].Title, areas[i].Title, areas[i].Order)
		}
	}
	keyboard, ok := cfg.Section(appconfig.Key)
	if !ok || keyboard.Title != "Keyboard" || keyboard.Into != config.GeneralKey {
		t.Fatalf("the keyboard is %+v", keyboard)
	}
	var keys []string
	for _, setting := range keyboard.Settings {
		keys = append(keys, setting.Key)
	}
	if !slices.Equal(keys, []string{appconfig.Option, appconfig.Vim, appconfig.LeaderWait, appconfig.Keys}) {
		t.Fatalf("the keyboard section has the settings %v", keys)
	}
	// Vi keys are a switch of the keyboard, off unless the user turns them on, and /keys opens the page that holds it
	if _, vim, _ := cfg.Setting(appconfig.Vim); vim.Title != "Vi keys" || vim.Default != false || vim.Slash != "keys" {
		t.Fatalf("the vi keys switch is %+v", vim)
	}
}

// Titles of the sections, in their order
func titles(sections []config.Section) []string {
	out := make([]string, 0, len(sections))
	for _, section := range sections {
		out = append(out, section.Title)
	}
	return out
}
