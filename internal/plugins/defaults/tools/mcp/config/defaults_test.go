package config

import (
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// TestServersFollowTheirSettingsByDefault verifies AutoReload defaults and prompt-cache help text.
func TestServersFollowTheirSettingsByDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	Register(cfg)
	_, setting, ok := cfg.Setting(AutoReload)
	if !ok || AutoReload != "tools.mcp.auto_reload" || AutoReload == ReloadConfirm {
		t.Fatalf("setting %q ok=%v", AutoReload, ok)
	}
	if setting.Default != true || setting.Title != "Follow settings" || setting.About != "Reconnect MCP servers when their settings change." ||
		setting.Help != "When off, changes wait for Reconnect or /reload-mcp, which preserves the model's prompt cache." {
		t.Errorf("unexpected AutoReload setting: %+v", setting)
	}
}

// TestSamplingToolSettingsSayWhatTheyDo verifies defaults and descriptions for sampling tool settings.
func TestSamplingToolSettingsSayWhatTheyDo(t *testing.T) {
	rounds := ServerField(Sampling + ".max_tool_rounds")
	if rounds.About != "Maximum consecutive tool calls before requiring a text reply." ||
		rounds.Help != "Resets on any text reply; 0 disables tool calls. Exceeding this limit returns an error to the server." {
		t.Errorf("rounds About/Help = %q, %q", rounds.About, rounds.Help)
	}
	if rounds.Default != 5 || rounds.Counts != "rounds" || rounds.Least == nil || *rounds.Least != 0 {
		t.Errorf("rounds defaults = %v %s, least = %v", rounds.Default, rounds.Counts, rounds.Least)
	}
	tools := ServerField(Sampling + ".expose_client_tools")
	if tools.About != "Let model requests from the server offer the model tools." ||
		tools.Help != "The server runs each tool the model calls and sends the results back, within the Rounds limit." {
		t.Errorf("tools About/Help = %q, %q", tools.About, tools.Help)
	}
	if tools.Default != false {
		t.Errorf("tools Default = %v, want false", tools.Default)
	}
}
