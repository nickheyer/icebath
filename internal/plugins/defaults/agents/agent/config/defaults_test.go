package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
