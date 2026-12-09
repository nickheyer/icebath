package config

import (
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// TestServersFollowTheirSettingsByDefault pins the switch that reconnects the servers a change of their settings touches to upstream's
// mcp.auto_reload_on_config_change: on unless turned off, kept apart from the confirmation of /reload-mcp, with the prompt cache named as
// the reason to turn it off.
func TestServersFollowTheirSettingsByDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	Register(cfg)
	_, setting, ok := cfg.Setting(AutoReload)
	if !ok || AutoReload != "tools.mcp.auto_reload" || AutoReload == ReloadConfirm {
		t.Fatalf("the switch is declared under %q: %v", AutoReload, ok)
	}
	if setting.Default != true || setting.Title != "Follow settings" || setting.About != "Reconnect MCP servers when their settings change." ||
		setting.Help != "When off, changes wait for Reconnect or /reload-mcp, which keeps the model's prompt cache." {
		t.Errorf("the switch is declared as %+v", setting)
	}
}

// TestSamplingToolSettingsSayWhatTheyDo pins the texts of the two sampling tool settings to what the sampler does with them: a round is one
// answer with tool calls, the count runs across requests until a text answer and 0 allows none, and the tools a request offers are the
// server's own, run by the server.
func TestSamplingToolSettingsSayWhatTheyDo(t *testing.T) {
	rounds := ServerField(Sampling + ".max_tool_rounds")
	if rounds.About != "Tool call answers in a row before the model must answer in text." ||
		rounds.Help != "A text answer starts the count again, and 0 allows no tool calls. A server that asks for more tool calls in a row gets an error." {
		t.Errorf("the rounds setting says %q, %q", rounds.About, rounds.Help)
	}
	if rounds.Default != 5 || rounds.Counts != "rounds" || rounds.Least == nil || *rounds.Least != 0 {
		t.Errorf("the rounds setting defaults to %v %s from %v", rounds.Default, rounds.Counts, rounds.Least)
	}
	tools := ServerField(Sampling + ".expose_client_tools")
	if tools.About != "Let model requests from the server offer the model tools." ||
		tools.Help != "The server runs each tool the model calls and sends the results back, within the Rounds limit." {
		t.Errorf("the tools setting says %q, %q", tools.About, tools.Help)
	}
	if tools.Default != false {
		t.Errorf("the tools setting defaults to %v", tools.Default)
	}
}
