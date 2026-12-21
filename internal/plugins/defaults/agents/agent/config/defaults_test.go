package config_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
)

// settings initializes a config instance with agent sections registered and the default profile active.
func settings(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	none := func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }
	agentconfig.Register(cfg, none, none, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

// TestWhatTheChatsShowIsKeptOnceForEveryProfile verifies that display, working, and CLI settings are stored globally rather than per profile.
func TestWhatTheChatsShowIsKeptOnceForEveryProfile(t *testing.T) {
	cfg, dir := settings(t)
	for key, value := range map[string]any{agentconfig.Density: display.DensityCompact, agentconfig.BellDone: true,
		agentconfig.Markup: agentconfig.MarkupRaw} {
		if !cfg.Global(key) {
			t.Errorf("%s should be global", key)
		}
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.Global(agentconfig.MaxTurns) {
		t.Errorf("%s should be profile-scoped", agentconfig.MaxTurns)
	}
	if err := cfg.Set(agentconfig.MaxTurns, 5); err != nil {
		t.Fatal(err)
	}
	every, _ := os.ReadFile(filepath.Join(dir, "config.yaml"))
	own, _ := os.ReadFile(filepath.Join(dir, "profiles", "default", "config.yaml"))
	for _, section := range []string{agentconfig.DisplayKey, agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if !strings.Contains(string(every), section+":") || strings.Contains(string(own), section+":") {
			t.Errorf("%s not isolated to shared config: shared %q, profile %q", section, every, own)
		}
	}
	if !strings.Contains(string(own), "max_turns: 5") || strings.Contains(string(every), "max_turns") {
		t.Errorf("max_turns not isolated to profile config: shared %q, profile %q", every, own)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(agentconfig.Density); got != display.DensityCompact {
		t.Errorf("other profile density = %q, want %q", got, display.DensityCompact)
	}
	if !cfg.GetBool(agentconfig.BellDone) {
		t.Error("other profile bell_done = false, want true")
	}
	if got := cfg.GetString(agentconfig.Markup); got != agentconfig.MarkupRaw {
		t.Errorf("other profile markup = %q, want %q", got, agentconfig.MarkupRaw)
	}
	if got := cfg.GetInt(agentconfig.MaxTurns); got != 0 {
		t.Errorf("other profile max_turns = %d, want 0", got)
	}
}

// TestEverySectionOfTheAgentIsKeptAsItSays verifies that each agent section is registered once with its declared global or profile scope.
func TestEverySectionOfTheAgentIsKeptAsItSays(t *testing.T) {
	cfg, _ := settings(t)
	listed := map[string]int{}
	for _, section := range cfg.Sections() {
		listed[section.Key]++
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("%s declared global but resolved as profile-scoped", section.Key)
		}
	}
	for _, key := range []string{agentconfig.Key, agentconfig.Mixtures, agentconfig.PromptKey, agentconfig.LoopKey, agentconfig.DisplayKey,
		agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if listed[key] != 1 {
			t.Errorf("%s registered %d times, want 1", key, listed[key])
		}
	}
	for _, key := range []string{agentconfig.DisplayKey, agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if section, ok := cfg.Section(key); !ok || !section.Global || section.Parent != "" {
			t.Errorf("%s: found=%t global=%t parent=%q, want top-level global section", key, ok, section.Global,
				section.Parent)
		}
	}
}

// TestAgentConfigClientsScopeAndDomain verifies Clients, Scope, Domain metadata, and copy updates across all agent sections.
func TestAgentConfigClientsScopeAndDomain(t *testing.T) {
	cfg, _ := settings(t)
	// Registering the referenced auxiliary timeout target lets CheckFollows validate every agent setting cleanly.
	cfg.Register(config.Sections{
		{Key: auxiliaryconfig.Key, Title: "Helper models", About: "Helper task models"},
		{
			Key:    auxiliaryconfig.Key + "." + agentconfig.AdviceTask,
			Parent: auxiliaryconfig.Key,
			Title:  "Advice",
			About:  "Mixture advice helper",
			Settings: []config.Setting{{
				Key:     auxiliaryconfig.Key + "." + agentconfig.AdviceTask + "." + auxiliaryconfig.Timeout,
				Title:   "Timeout",
				About:   "Helper timeout.",
				Default: time.Second,
			}},
		},
	})
	if err := cfg.CheckFollows(); err != nil {
		t.Fatalf("CheckFollows() = %v, want nil", err)
	}

	tuiOnly := []string{config.ClientTUI}
	cliOnly := []string{config.ClientCLI}
	cases := []struct {
		key     string
		clients []string
		scope   config.Scope
	}{
		{agentconfig.Timestamps, nil, config.ScopeClient},
		{agentconfig.Density, nil, config.ScopeClient},
		{agentconfig.Detail, nil, config.ScopeClient},
		{agentconfig.ToolProgress, nil, config.ScopeClient},
		{agentconfig.FocusView, nil, config.ScopeClient},
		{agentconfig.FocusSaved, nil, config.ScopeClient},
		{agentconfig.Folds, nil, config.ScopeClient},
		{agentconfig.Sections, nil, config.ScopeClient},
		{agentconfig.ReasoningFull, nil, config.ScopeClient},
		{agentconfig.TimeFormat, nil, config.ScopeClient},
		{agentconfig.StatusBar, tuiOnly, config.ScopeClient},
		{agentconfig.StatusFields, tuiOnly, config.ScopeClient},
		{agentconfig.Battery, tuiOnly, config.ScopeClient},
		{agentconfig.BellDone, tuiOnly, config.ScopeClient},
		{agentconfig.BellQuestion, tuiOnly, config.ScopeClient},
		{agentconfig.BellFailed, tuiOnly, config.ScopeClient},
		{agentconfig.BellAfter, tuiOnly, config.ScopeClient},
		{agentconfig.AgentsHint, tuiOnly, config.ScopeClient},
		{agentconfig.Interim, nil, config.ScopeGlobal},
		{agentconfig.Markup, cliOnly, config.ScopeClient},
		{agentconfig.Layout, cliOnly, config.ScopeClient},
		{agentconfig.Splash, tuiOnly, config.ScopeClient},
		{agentconfig.TurnSummary, nil, config.ScopeClient},
		{agentconfig.Thinking, nil, config.ScopeClient},
		{agentconfig.OrphanEndGrace, nil, config.ScopeProfile},
		{agentconfig.QuietWarnings, nil, config.ScopeProfile},
		{agentconfig.MaxTurns, nil, config.ScopeProfile},
	}
	for _, tc := range cases {
		sec, set, ok := cfg.Setting(tc.key)
		if !ok {
			t.Fatalf("missing setting %s", tc.key)
		}
		if got := config.EffectiveClients(sec, set); !slices.Equal(got, tc.clients) {
			t.Errorf("%s EffectiveClients = %v, want %v", tc.key, got, tc.clients)
		}
		if got := cfg.EffectiveScope(sec, set); got != tc.scope {
			t.Errorf("%s EffectiveScope = %v, want %v", tc.key, got, tc.scope)
		}
	}

	wantDomains := map[string]config.Domain{
		agentconfig.Provider: {
			Domain:  "model",
			Service: "icebath.provider.v1.ProviderService",
			RPCs:    []string{"List", "Specs", "Models", "Guard", "Allow", "SetPrimary"},
			Label:   "Model",
		},
		agentconfig.Model: {
			Domain:  "model",
			Service: "icebath.provider.v1.ProviderService",
			RPCs:    []string{"List", "Models", "Guard", "Allow", "SetPrimary"},
			Label:   "Model",
		},
		agentconfig.Aliases: {
			Domain:  "agent.aliases",
			Service: "icebath.plugins.agent.v1.AgentService",
			RPCs:    []string{"Aliases", "SaveAlias", "RemoveAlias"},
			Label:   "Model shortcuts",
		},
		agentconfig.QuickCommands: {
			Domain:  "agent.quick_commands",
			Service: "icebath.plugins.agent.v1.AgentService",
			RPCs:    []string{"QuickCommands", "SaveQuickCommand", "RemoveQuickCommand"},
			Label:   "Quick commands",
		},
		agentconfig.Personalities: {
			Domain:  "agent.personalities",
			Service: "icebath.plugins.agent.v1.AgentService",
			RPCs:    []string{"Personalities", "SavePersonality", "RemovePersonality"},
			Label:   "Personalities",
		},
	}
	seenCustom := map[string]bool{}
	for _, sec := range cfg.Sections() {
		if !isAgentSection(sec.Key) {
			continue
		}
		for _, set := range sec.Settings {
			if !set.Custom {
				continue
			}
			seenCustom[set.Key] = true
			got := config.EffectiveDomain(sec, set)
			if got == nil {
				t.Fatalf("Custom setting %s is missing Domain metadata", set.Key)
			}
			want, ok := wantDomains[set.Key]
			if !ok {
				t.Errorf("unexpected Custom setting %s without test expectation", set.Key)
				continue
			}
			if got.Domain != want.Domain || got.Service != want.Service || !slices.Equal(got.RPCs, want.RPCs) ||
				got.Label != want.Label {
				t.Errorf("%s Domain = %+v, want %+v", set.Key, *got, want)
			}
		}
	}
	for key := range wantDomains {
		if !seenCustom[key] {
			t.Errorf("expected Custom setting %s not found", key)
		}
	}

	// Verify key copy rewrites in agent and display configs.
	_, orphan, _ := cfg.Setting(agentconfig.OrphanEndGrace)
	if orphan.Title != "Orphaned session delay" || orphan.About != "Time before a disconnected session ends automatically." ||
		orphan.Help != "Stops orphaned sessions after an abrupt client exit." {
		t.Errorf("orphan_end_grace copy = (%q, %q, %q)", orphan.Title, orphan.About, orphan.Help)
	}
	_, quiet, _ := cfg.Setting(agentconfig.QuietWarnings)
	if quiet.Title != "Hide background warnings" ||
		quiet.About != "Hide background warnings from the session view while the agent still reads them." {
		t.Errorf("suppress_warning_notifications copy = (%q, %q)", quiet.Title, quiet.About)
	}
	_, moa, _ := cfg.Setting(agentconfig.MixtureActive)
	if moa.Help != "Pick a preset in session settings or here." {
		t.Errorf("agent.moa.active_preset Help = %q", moa.Help)
	}
	if apps := agentconfig.Apps(); len(apps) == 0 || apps[0].Value != "tui" ||
		apps[0].Title != "Terminal app" || apps[0].About != "The terminal interface" {
		t.Errorf("Apps() = %+v", apps)
	}
	_, toolProg, _ := cfg.Setting(agentconfig.ToolProgress)
	if toolProg.Title != "Tool calls" {
		t.Errorf("tool_progress Title = %q, want Tool calls", toolProg.Title)
	}
	_, density, _ := cfg.Setting(agentconfig.Density)
	if density.About != "Vertical spacing between blocks in replies." {
		t.Errorf("density About = %q", density.About)
	}
	_, focus, _ := cfg.Setting(agentconfig.FocusView)
	if focus.About != "Hide routine tool calls while working and summarize hidden calls afterward." {
		t.Errorf("focus_view About = %q", focus.About)
	}
	_, statusBar, _ := cfg.Setting(agentconfig.StatusBar)
	opts := statusBar.Options()
	if len(opts) != 3 || opts[0].Title != "Top" || opts[1].Title != "Bottom" ||
		opts[2].About != "Only in session details while activity stays visible" {
		t.Errorf("status_bar options = %+v", opts)
	}
	for _, field := range agentconfig.Fields() {
		if field.Value == agentconfig.FieldModel && field.About != "The active model and provider" {
			t.Errorf("FieldModel About = %q, want The active model and provider", field.About)
		}
	}
}

// TestAgentConfigCopyHygiene verifies that agent config titles, summaries, help text, and options follow copy rules and do not contain banned words.
func TestAgentConfigCopyHygiene(t *testing.T) {
	cfg, _ := settings(t)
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
	var checkSetting func(prefix string, set config.Setting)
	checkSetting = func(prefix string, set config.Setting) {
		id := set.Key
		if id == "" {
			id = prefix
		}
		if len(set.Title) > 28 || len(strings.Fields(set.Title)) > 4 {
			t.Errorf("%s Title %q exceeds limits", id, set.Title)
		}
		if len(set.About) > 90 || !strings.HasSuffix(set.About, ".") {
			t.Errorf("%s About %q violates setting About rule", id, set.About)
		}
		if set.Help != "" && (len(set.Help) > 200 || (!strings.HasSuffix(set.Help, ".") && !strings.HasSuffix(set.Help, "?"))) {
			t.Errorf("%s Help %q violates setting Help rule", id, set.Help)
		}
		checkText(id+".Title", set.Title)
		checkText(id+".About", set.About)
		checkText(id+".Help", set.Help)
		if set.Options != nil {
			for _, opt := range set.Options() {
				if len(opt.Title) > 24 {
					t.Errorf("%s option %q Title %q exceeds 24 chars", id, opt.Value, opt.Title)
				}
				if len(opt.About) > 70 || strings.HasSuffix(opt.About, ".") {
					t.Errorf("%s option %q About %q violates option About rule", id, opt.Value, opt.About)
				}
				checkText(id+".opt."+opt.Value+".Title", opt.Title)
				checkText(id+".opt."+opt.Value+".About", opt.About)
			}
		}
		if set.Entry != nil {
			if set.Entry.Names != nil {
				for _, opt := range set.Entry.Names() {
					if len(opt.Title) > 24 {
						t.Errorf("%s entry name %q Title %q exceeds 24 chars", id, opt.Value, opt.Title)
					}
					if len(opt.About) > 70 || strings.HasSuffix(opt.About, ".") {
						t.Errorf("%s entry name %q About %q violates option About rule", id, opt.Value, opt.About)
					}
					checkText(id+".name."+opt.Value+".Title", opt.Title)
					checkText(id+".name."+opt.Value+".About", opt.About)
				}
			}
			for _, field := range set.Entry.Fields {
				checkSetting(id+"."+field.Key, field)
			}
		}
	}
	for _, sec := range cfg.Sections() {
		if !isAgentSection(sec.Key) {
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
			checkSetting(sec.Key, set)
		}
	}
}

// isAgentSection reports whether key belongs to a section registered by agentconfig.
func isAgentSection(key string) bool {
	return key == agentconfig.Key || strings.HasPrefix(key, agentconfig.Key+".") ||
		key == agentconfig.DisplayKey || key == agentconfig.WorkingKey || key == agentconfig.PrintedKey
}
