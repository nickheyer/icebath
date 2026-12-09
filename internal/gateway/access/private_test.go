package access_test

import (
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Checks that every one of the settings a variable sets is Private, so no command the agent runs gets the variable, and that each variable
// wanted sets one of them
func private(t *testing.T, of string, settings []config.Setting, want ...string) {
	t.Helper()
	set := map[string]bool{}
	for _, setting := range settings {
		if len(setting.Env) == 0 {
			continue
		}
		if !setting.Private {
			t.Errorf("%s: %s is set by %v and is not Private, so a command the agent runs gets it", of, setting.Key, setting.Env)
		}
		for _, variable := range setting.Env {
			set[variable] = true
		}
	}
	for _, variable := range want {
		if !set[variable] {
			t.Errorf("%s: no setting is set by %s", of, variable)
		}
	}
}

// Each variable that sets who may write to a chat app is icebath's alone, on an app with every ability and on one that itself lets in only
// who may write. Without a start for the variables no setting has one, and none is marked
func TestNoCommandGetsTheVariablesOfWhoMayWrite(t *testing.T) {
	every := access.Shape{Env: "SIGNAL", Groups: true, Mentions: true, Bots: true, Roles: true, ID: "a phone number",
		Strangers: accessconfig.Ignore}
	private(t, "every ability", access.Settings(gatewayconfig.Platform("signal"), every), "SIGNAL_ALLOWED_USERS", "SIGNAL_ALLOW_ALL_USERS",
		"SIGNAL_DM_POLICY", "SIGNAL_BLOCKED_USERS", "SIGNAL_GROUP_ALLOWED_USERS", "SIGNAL_REQUIRE_MENTION", "SIGNAL_ALLOW_BOTS",
		"SIGNAL_ALLOWED_ROLES", "SIGNAL_GROUP_USER_ALLOWED_COMMANDS")
	trusted := access.Shape{Env: "RELAY", Groups: true, Mentions: true, Bots: true, Roles: true, Trusted: true}
	private(t, "an app that lets in only who may write", access.Settings(gatewayconfig.Platform("relay"), trusted), "RELAY_BLOCKED_USERS",
		"RELAY_ALLOWED_CHATS", "RELAY_REQUIRE_MENTION", "RELAY_ALLOW_BOTS", "RELAY_GROUP_ALLOW_ADMIN_FROM")
	every.Env = ""
	for _, setting := range access.Settings(gatewayconfig.Platform("signal"), every) {
		if len(setting.Env) > 0 || setting.Private {
			t.Errorf("without a start for the variables %s is set by %v and Private is %t", setting.Key, setting.Env, setting.Private)
		}
	}
}

// Each variable that sets one of the settings every chat app shares is icebath's alone, on an app with every ability of Has and on one with
// none of them
func TestNoCommandGetsTheVariablesEveryAppShares(t *testing.T) {
	every := gatewayconfig.Has{Reactions: true, ReactionsOn: true, Silent: true, Threads: true, Off: true, Quotes: true, Private: true,
		Tasks: true, Words: true}
	private(t, "every ability", gatewayconfig.Common("discord", "Discord", every), "DISCORD_ENABLED", "DISCORD_HOME_CHANNEL",
		"DISCORD_REACTIONS", "DISCORD_NOTIFICATIONS", "DISCORD_REPLY_TO_MODE", "DISCORD_AUTO_THREAD", "DISCORD_NO_THREAD_CHANNELS",
		"DISCORD_NOTICE_DELIVERY", "DISCORD_TASK_CARDS", "DISCORD_TOOL_PROGRESS", "DISCORD_TYPING_STATUS_TEXT")
	private(t, "no ability", gatewayconfig.Common("whatsapp", "WhatsApp", gatewayconfig.Has{}), "WHATSAPP_ENABLED",
		"WHATSAPP_HOME_CHANNEL", "WHATSAPP_TOOL_PROGRESS")
}

// Each variable that sets one of a chat app's own settings is icebath's alone once its section marks them, a secret among them, while a
// setting no variable sets and one that a variable the app leaves open sets are left as they were, in the slice and the order given
func TestNoCommandGetsTheVariablesOfAnAppsOwnSettings(t *testing.T) {
	settings := []config.Setting{
		{Key: "gateway.sample.server_url", Env: []string{"SAMPLE_SERVER_URL", "SAMPLE_HOST"}},
		{Key: "gateway.sample.token", Env: []string{"SAMPLE_TOKEN"}, Secret: true},
		{Key: "gateway.sample.cursor"},
	}
	marked := gatewayconfig.Private(settings)
	private(t, "an app's own settings", marked, "SAMPLE_SERVER_URL", "SAMPLE_HOST", "SAMPLE_TOKEN")
	if len(marked) != len(settings) || &marked[0] != &settings[0] {
		t.Fatalf("the app's settings came back as %d other settings", len(marked))
	}
	for i, key := range []string{"gateway.sample.server_url", "gateway.sample.token", "gateway.sample.cursor"} {
		if marked[i].Key != key {
			t.Errorf("setting %d is %s, want %s", i, marked[i].Key, key)
		}
	}
	if marked[2].Private || marked[2].Secret {
		t.Errorf("a setting no variable sets is Private %t and Secret %t", marked[2].Private, marked[2].Secret)
	}
	if !marked[1].Secret {
		t.Error("a secret setting of the app is no longer Secret")
	}
	// A setting that a variable left open sets as well stays as it was, whichever of its variables that is, and the others are marked
	shared := gatewayconfig.Private([]config.Setting{
		{Key: "gateway.sample.project", Env: []string{"SAMPLE_PROJECT", "SHARED_PROJECT"}},
		{Key: "gateway.sample.profile", Env: []string{"SAMPLE_PROFILE"}},
		{Key: "gateway.sample.server_url", Env: []string{"SAMPLE_SERVER_URL"}},
	}, "SHARED_PROJECT", "SAMPLE_PROFILE")
	if shared[0].Private || shared[1].Private {
		t.Errorf("a setting a variable left open sets is Private: %s %t, %s %t", shared[0].Key, shared[0].Private, shared[1].Key,
			shared[1].Private)
	}
	if !shared[2].Private {
		t.Errorf("%s, which no variable left open sets, is not Private", shared[2].Key)
	}
}

// Each variable that sets one of the access settings every chat app shares is icebath's alone, in the section as the chat apps register it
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
		t.Fatal("the access section is not registered")
	}
	private(t, "the access section", section.Settings, "GATEWAY_ALLOWED_USERS", "GATEWAY_ALLOW_ALL_USERS",
		"GATEWAY_UNAUTHORIZED_DM_BEHAVIOR", "GATEWAY_UNAUTHORIZED_DM_DECLINE_MESSAGE", "GATEWAY_BLOCKED_USERS", "GATEWAY_ADMINS")
}
