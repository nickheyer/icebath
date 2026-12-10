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

// Verify Style belongs to the global Theme section (not General) and Keyboard is folded into General.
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
		t.Fatalf("Style section = %q, want %q", section.Key, appconfig.Theme)
	}
	if setting.Title != "Style" || setting.Picks != appconfig.PickStyle || setting.Slash != "style" ||
		setting.Default != stylefile.DefaultName {
		t.Fatalf("Style setting = %+v", setting)
	}
	if section.Title != "Theme" || section.Group != config.GroupApp || !section.Global || !section.Menu() || section.Parent != "" {
		t.Fatalf("Theme = %+v", section)
	}
	// Collect top-level app areas in menu order.
	var areas []config.Section
	for _, at := range config.Listed(cfg.Sections()) {
		if at.Menu() && at.Group == config.GroupApp {
			areas = append(areas, at)
		}
		held := slices.ContainsFunc(at.Settings, func(kept config.Setting) bool { return kept.Key == appconfig.Style })
		if (at.Key == config.GeneralKey || at.Into == config.GeneralKey) && held {
			t.Errorf("%s unexpectedly contains Style", at.Title)
		}
	}
	general := slices.IndexFunc(areas, func(area config.Section) bool { return area.Key == config.GeneralKey })
	if general < 0 || general+1 >= len(areas) || areas[general+1].Key != appconfig.Theme {
		t.Fatalf("app areas = %v, expected Theme after General", titles(areas))
	}
	for i := 1; i < len(areas); i++ {
		if areas[i].Order == areas[i-1].Order {
			t.Errorf("%s and %s share order %d", areas[i-1].Title, areas[i].Title, areas[i].Order)
		}
	}
	keyboard, ok := cfg.Section(appconfig.Key)
	if !ok || keyboard.Title != "Keyboard" || keyboard.Into != config.GeneralKey {
		t.Fatalf("Keyboard section = %+v", keyboard)
	}
	var keys []string
	for _, setting := range keyboard.Settings {
		keys = append(keys, setting.Key)
	}
	if !slices.Equal(keys, []string{appconfig.Option, appconfig.Vim, appconfig.LeaderWait, appconfig.Keys}) {
		t.Fatalf("Keyboard settings = %v", keys)
	}
	// Verify Vi keys is a Keyboard toggle defaulting to false under /keys.
	if _, vim, _ := cfg.Setting(appconfig.Vim); vim.Title != "Vi keys" || vim.Default != false || vim.Slash != "keys" {
		t.Fatalf("Vi keys setting = %+v", vim)
	}
}

// titles returns section titles in order.
func titles(sections []config.Section) []string {
	out := make([]string, 0, len(sections))
	for _, section := range sections {
		out = append(out, section.Title)
	}
	return out
}
