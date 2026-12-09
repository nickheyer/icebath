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

// Settings with the agent's sections registered the way the agent registers them, and a profile with no providers, personalities or
// chat apps in use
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

// How session windows show, what they do while the agent works and how a command line session prints are kept once for every profile,
// in the file every profile shares. The agent's own settings are kept by each profile
func TestWhatTheChatsShowIsKeptOnceForEveryProfile(t *testing.T) {
	cfg, dir := settings(t)
	for key, value := range map[string]any{agentconfig.Density: display.DensityCompact, agentconfig.BellDone: true,
		agentconfig.Markup: agentconfig.MarkupRaw} {
		if !cfg.Global(key) {
			t.Errorf("%s is kept by each profile", key)
		}
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.Global(agentconfig.MaxTurns) {
		t.Errorf("%s is kept once for every profile", agentconfig.MaxTurns)
	}
	if err := cfg.Set(agentconfig.MaxTurns, 5); err != nil {
		t.Fatal(err)
	}
	every, _ := os.ReadFile(filepath.Join(dir, "config.yaml"))
	own, _ := os.ReadFile(filepath.Join(dir, "profiles", "default", "config.yaml"))
	for _, section := range []string{agentconfig.DisplayKey, agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if !strings.Contains(string(every), section+":") || strings.Contains(string(own), section+":") {
			t.Errorf("%s is not only in the shared file: shared %q, profile %q", section, every, own)
		}
	}
	if !strings.Contains(string(own), "max_turns: 5") || strings.Contains(string(every), "max_turns") {
		t.Errorf("max_turns is not only in the profile's file: shared %q, profile %q", every, own)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString(agentconfig.Density); got != display.DensityCompact {
		t.Errorf("another profile reads density %q", got)
	}
	if !cfg.GetBool(agentconfig.BellDone) {
		t.Error("another profile reads the bell as off")
	}
	if got := cfg.GetString(agentconfig.Markup); got != agentconfig.MarkupRaw {
		t.Errorf("another profile reads markup %q", got)
	}
	if got := cfg.GetInt(agentconfig.MaxTurns); got != agentconfig.Steps {
		t.Errorf("another profile reads max_turns %d", got)
	}
}

// The agent registers each section once, and a section that says it is kept once for every profile really is: a key takes its scope
// from its first name, and no section that comes and goes with a profile can set that scope
func TestEverySectionOfTheAgentIsKeptAsItSays(t *testing.T) {
	cfg, _ := settings(t)
	listed := map[string]int{}
	for _, section := range cfg.Sections() {
		listed[section.Key]++
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("%s says it is kept once for every profile, and each profile keeps it", section.Key)
		}
	}
	for _, key := range []string{agentconfig.Key, agentconfig.Mixtures, agentconfig.PromptKey, agentconfig.LoopKey, agentconfig.DisplayKey,
		agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if listed[key] != 1 {
			t.Errorf("%s is listed %d times", key, listed[key])
		}
	}
	for _, key := range []string{agentconfig.DisplayKey, agentconfig.WorkingKey, agentconfig.PrintedKey} {
		if section, ok := cfg.Section(key); !ok || !section.Global || section.Parent != "" {
			t.Errorf("%s is not a section at the top kept once for every profile: found %t, global %t, under %q", key, ok, section.Global,
				section.Parent)
		}
	}
}
