package config_test

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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

// TestAppConfigClientsScopeAndEnv verifies which clients each setting is for, the scope each resolves to, and the timeout variables.
func TestAppConfigClientsScopeAndEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_STARTUP_TIMEOUT_MS", "")
	t.Setenv("ICEBATH_RPC_TIMEOUT_MS", "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)

	if err := cfg.CheckFollows(); err != nil {
		t.Fatalf("CheckFollows() = %v, want nil", err)
	}

	win, ok := cfg.Section(appconfig.Window)
	if !ok {
		t.Fatalf("missing section %s", appconfig.Window)
	}
	if len(win.Clients) != 0 || cfg.EffectiveSectionScope(win) != config.ScopeGlobal {
		t.Errorf("app.window clients=%v scope=%v, want empty and ScopeGlobal", win.Clients, cfg.EffectiveSectionScope(win))
	}

	tuiOnly := []string{config.ClientTUI}
	tuiAndCLI := []string{config.ClientTUI, config.ClientCLI}
	cases := []struct {
		key     string
		clients []string
		scope   config.Scope
	}{
		{appconfig.Mode, nil, config.ScopeClient},
		{appconfig.Direction, nil, config.ScopeClient},
		{appconfig.Style, nil, config.ScopeClient},
		{appconfig.Light, nil, config.ScopeClient},
		{appconfig.Indicator, tuiOnly, config.ScopeClient},
		{appconfig.Motion, nil, config.ScopeClient},
		{appconfig.Comet, tuiOnly, config.ScopeClient},
		{appconfig.Option, tuiOnly, config.ScopeClient},
		{appconfig.Vim, tuiOnly, config.ScopeClient},
		{appconfig.LeaderWait, tuiOnly, config.ScopeClient},
		{appconfig.Keys, tuiOnly, config.ScopeClient},
		{appconfig.FrameRate, tuiOnly, config.ScopeClient},
		{appconfig.FrameLog, tuiOnly, config.ScopeClient},
		{appconfig.FrameLogFloor, tuiOnly, config.ScopeClient},
		{appconfig.FrameLogFile, tuiOnly, config.ScopeClient},
		{appconfig.Tracking, tuiOnly, config.ScopeClient},
		{appconfig.TermuxLayout, tuiOnly, config.ScopeClient},
		{appconfig.Scroll, tuiOnly, config.ScopeClient},
		{appconfig.FoldLines, tuiOnly, config.ScopeClient},
		{appconfig.FoldCharacters, tuiOnly, config.ScopeClient},
		{appconfig.StashReturn, tuiOnly, config.ScopeClient},
		{appconfig.Summary, tuiOnly, config.ScopeClient},
		{appconfig.Reopen, tuiOnly, config.ScopeClient},
		{appconfig.StartupWait, nil, config.ScopeGlobal},
		{appconfig.RequestWait, nil, config.ScopeGlobal},
		{appconfig.Tips, nil, config.ScopeGlobal},
		{appconfig.UTF8, tuiAndCLI, config.ScopeClient},
		{appconfig.Copy, tuiOnly, config.ScopeClient},
		{appconfig.TerminalTitle, tuiOnly, config.ScopeClient},
		{appconfig.TerminalStatus, tuiOnly, config.ScopeClient},
		{appconfig.TerminalResume, tuiOnly, config.ScopeClient},
		{appconfig.Notify, tuiOnly, config.ScopeClient},
	}
	for _, tc := range cases {
		sec, set, found := cfg.Setting(tc.key)
		if !found {
			t.Fatalf("missing setting %s", tc.key)
		}
		if got := config.EffectiveClients(sec, set); !slices.Equal(got, tc.clients) {
			t.Errorf("%s EffectiveClients = %v, want %v", tc.key, got, tc.clients)
		}
		if got := cfg.EffectiveScope(sec, set); got != tc.scope {
			t.Errorf("%s EffectiveScope = %v, want %v", tc.key, got, tc.scope)
		}
	}

	_, startup, _ := cfg.Setting(appconfig.StartupWait)
	if !slices.Equal(startup.Env, []string{"ICEBATH_STARTUP_TIMEOUT_MS"}) {
		t.Errorf("startup_wait Env = %v, want [ICEBATH_STARTUP_TIMEOUT_MS]", startup.Env)
	}
	_, request, _ := cfg.Setting(appconfig.RequestWait)
	if !slices.Equal(request.Env, []string{"ICEBATH_RPC_TIMEOUT_MS"}) {
		t.Errorf("request_wait Env = %v, want [ICEBATH_RPC_TIMEOUT_MS]", request.Env)
	}

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ICEBATH_STARTUP_TIMEOUT_MS", "20000")
	t.Setenv("ICEBATH_RPC_TIMEOUT_MS", "90000")
	if got := cfg.GetDuration(appconfig.StartupWait); got != 20*time.Second {
		t.Errorf("startup_wait with ICEBATH_STARTUP_TIMEOUT_MS = %v, want 20s", got)
	}
	if got := cfg.GetDuration(appconfig.RequestWait); got != 90*time.Second {
		t.Errorf("request_wait with ICEBATH_RPC_TIMEOUT_MS = %v, want 90s", got)
	}
}

// TestAppConfigCopyHygiene verifies that app config titles, summaries, help text, and options follow copy rules and do not contain banned words.
func TestAppConfigCopyHygiene(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	appconfig.Register(cfg)

	banned := []*regexp.Regexp{
		regexp.MustCompile(`;`),
		regexp.MustCompile(`(?i)\bits\b`),
		regexp.MustCompile(`(?i)\bTUI\b`),
		regexp.MustCompile(`(?i)\bbackend`),
		regexp.MustCompile(`(?i)\bdirector(y|ies)\b`),
		regexp.MustCompile(`(?i)\bendpoint`),
		regexp.MustCompile(`(?i)\blog ?in\b|\blogins?\b`),
		regexp.MustCompile(`(?i)\bwhat the\b`),
	}
	checkText := func(place, text string) {
		for _, re := range banned {
			if re.MatchString(text) {
				t.Errorf("%s %q matches banned pattern %s", place, text, re.String())
			}
		}
	}
	for _, sec := range cfg.Sections() {
		if sec.Key != appconfig.Theme && !strings.HasPrefix(sec.Key, appconfig.Theme+".") &&
			sec.Key != appconfig.Key && !strings.HasPrefix(sec.Key, appconfig.Key+".") {
			continue
		}
		if len(sec.Title) > 24 || len(strings.Fields(sec.Title)) > 3 {
			t.Errorf("section %s Title %q exceeds limits", sec.Key, sec.Title)
		}
		if len(sec.About) > 60 || strings.HasSuffix(sec.About, ".") {
			t.Errorf("section %s About %q violates section About rule", sec.Key, sec.About)
		}
		checkText(sec.Key+".Title", sec.Title)
		checkText(sec.Key+".About", sec.About)
		for _, set := range sec.Settings {
			if len(set.Title) > 28 || len(strings.Fields(set.Title)) > 4 {
				t.Errorf("%s Title %q exceeds limits", set.Key, set.Title)
			}
			if len(set.About) > 90 || !strings.HasSuffix(set.About, ".") {
				t.Errorf("%s About %q violates setting About rule", set.Key, set.About)
			}
			if set.Help != "" && (len(set.Help) > 200 || (!strings.HasSuffix(set.Help, ".") && !strings.HasSuffix(set.Help, "?"))) {
				t.Errorf("%s Help %q violates setting Help rule", set.Key, set.Help)
			}
			checkText(set.Key+".Title", set.Title)
			checkText(set.Key+".About", set.About)
			checkText(set.Key+".Help", set.Help)
			if set.Options != nil {
				for _, opt := range set.Options() {
					if len(opt.Title) > 24 {
						t.Errorf("%s option %q Title %q exceeds 24 chars", set.Key, opt.Value, opt.Title)
					}
					if len(opt.About) > 70 || strings.HasSuffix(opt.About, ".") {
						t.Errorf("%s option %q About %q violates option About rule", set.Key, opt.Value, opt.About)
					}
					checkText(set.Key+".opt."+opt.Value+".Title", opt.Title)
					checkText(set.Key+".opt."+opt.Value+".About", opt.About)
				}
			}
		}
	}
}
