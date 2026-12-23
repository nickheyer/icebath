package access_test

import (
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// private checks that every env-bound setting is marked Private so agent commands cannot read it,
// and verifies that all expected environment variables are present.
func private(t *testing.T, of string, settings []config.Setting, want ...string) {
	t.Helper()
	set := map[string]bool{}
	for _, setting := range settings {
		if len(setting.Env) == 0 {
			continue
		}
		if !setting.Private {
			t.Errorf("%s: %s binds env %v without Private=true", of, setting.Key, setting.Env)
		}
		for _, variable := range setting.Env {
			set[variable] = true
		}
	}
	for _, variable := range want {
		if !set[variable] {
			t.Errorf("%s: missing setting for env %s", of, variable)
		}
	}
}

// Verify access control env vars are marked Private across full-featured apps, trusted apps, and empty Env prefixes.
func TestNoCommandGetsTheVariablesOfWhoMayWrite(t *testing.T) {
	every := access.Shape{Env: "SIGNAL", Groups: true, Mentions: true, Bots: true, Roles: true, ID: "a phone number",
		Strangers: accessconfig.Ignore}
	private(t, "full-featured app", access.Settings(gatewayconfig.Platform("signal"), every), "SIGNAL_ALLOWED_USERS", "SIGNAL_ALLOW_ALL_USERS",
		"SIGNAL_DM_POLICY", "SIGNAL_BLOCKED_USERS", "SIGNAL_GROUP_ALLOWED_USERS", "SIGNAL_REQUIRE_MENTION", "SIGNAL_ALLOW_BOTS",
		"SIGNAL_ALLOWED_ROLES", "SIGNAL_GROUP_USER_ALLOWED_COMMANDS")
	trusted := access.Shape{Env: "RELAY", Groups: true, Mentions: true, Bots: true, Roles: true, Trusted: true}
	private(t, "trusted app", access.Settings(gatewayconfig.Platform("relay"), trusted), "RELAY_BLOCKED_USERS",
		"RELAY_ALLOWED_CHATS", "RELAY_REQUIRE_MENTION", "RELAY_ALLOW_BOTS", "RELAY_GROUP_ALLOW_ADMIN_FROM")
	every.Env = ""
	for _, setting := range access.Settings(gatewayconfig.Platform("signal"), every) {
		if len(setting.Env) > 0 || setting.Private {
			t.Errorf("without Env prefix, %s has env=%v Private=%t", setting.Key, setting.Env, setting.Private)
		}
	}
}

// Verify shared gateway env vars are marked Private on full-capability and minimal apps.
func TestNoCommandGetsTheVariablesEveryAppShares(t *testing.T) {
	every := gatewayconfig.Has{Reactions: true, ReactionsOn: true, Silent: true, Threads: true, Off: true, Quotes: true, Private: true,
		Tasks: true, Words: true}
	private(t, "full-capability app", gatewayconfig.Common("discord", "Discord", every), "DISCORD_ENABLED", "DISCORD_HOME_CHANNEL",
		"DISCORD_REACTIONS", "DISCORD_NOTIFICATIONS", "DISCORD_REPLY_TO_MODE", "DISCORD_AUTO_THREAD", "DISCORD_NO_THREAD_CHANNELS",
		"DISCORD_NOTICE_DELIVERY", "DISCORD_TASK_CARDS", "DISCORD_TOOL_PROGRESS", "DISCORD_TYPING_STATUS_TEXT")
	private(t, "minimal app", gatewayconfig.Common("whatsapp", "WhatsApp", gatewayconfig.Has{}), "WHATSAPP_ENABLED",
		"WHATSAPP_HOME_CHANNEL", "WHATSAPP_TOOL_PROGRESS")
}

// Verify gatewayconfig.Private marks env-backed app settings while preserving non-env settings and open env vars.
func TestNoCommandGetsTheVariablesOfAnAppsOwnSettings(t *testing.T) {
	settings := []config.Setting{
		{Key: "gateway.sample.server_url", Env: []string{"SAMPLE_SERVER_URL", "SAMPLE_HOST"}},
		{Key: "gateway.sample.token", Env: []string{"SAMPLE_TOKEN"}, Secret: true},
		{Key: "gateway.sample.cursor"},
	}
	marked := gatewayconfig.Private(settings)
	private(t, "app-specific settings", marked, "SAMPLE_SERVER_URL", "SAMPLE_HOST", "SAMPLE_TOKEN")
	if len(marked) != len(settings) || &marked[0] != &settings[0] {
		t.Fatalf("gatewayconfig.Private returned %d different settings", len(marked))
	}
	for i, key := range []string{"gateway.sample.server_url", "gateway.sample.token", "gateway.sample.cursor"} {
		if marked[i].Key != key {
			t.Errorf("setting %d = %s, want %s", i, marked[i].Key, key)
		}
	}
	if marked[2].Private || marked[2].Secret {
		t.Errorf("non-env setting got Private=%t Secret=%t", marked[2].Private, marked[2].Secret)
	}
	if !marked[1].Secret {
		t.Error("secret setting lost Secret=true")
	}
	// Settings bound to an explicitly open env var must remain non-Private.
	shared := gatewayconfig.Private([]config.Setting{
		{Key: "gateway.sample.project", Env: []string{"SAMPLE_PROJECT", "SHARED_PROJECT"}},
		{Key: "gateway.sample.profile", Env: []string{"SAMPLE_PROFILE"}},
		{Key: "gateway.sample.server_url", Env: []string{"SAMPLE_SERVER_URL"}},
	}, "SHARED_PROJECT", "SAMPLE_PROFILE")
	if shared[0].Private || shared[1].Private {
		t.Errorf("setting with open env var marked Private: %s=%t, %s=%t", shared[0].Key, shared[0].Private, shared[1].Key,
			shared[1].Private)
	}
	if !shared[2].Private {
		t.Errorf("%s without open env var was not marked Private", shared[2].Key)
	}
}

// Verify all shared access section env vars are marked Private after registration.
func TestNoCommandGetsTheVariablesOfTheAccessSection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	gatewayconfig.Register(cfg)
	accessconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	section, ok := cfg.Section(accessconfig.Key)
	if !ok {
		t.Fatal("access section not registered")
	}
	private(t, "access section", section.Settings, "GATEWAY_ALLOWED_USERS", "GATEWAY_ALLOW_ALL_USERS",
		"GATEWAY_UNAUTHORIZED_DM_BEHAVIOR", "GATEWAY_UNAUTHORIZED_DM_DECLINE_MESSAGE", "GATEWAY_BLOCKED_USERS", "GATEWAY_ADMINS")
}
