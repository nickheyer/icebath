package kernel

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
)

// TestNoCommandGetsWhatItsOwnersKeep verifies that child command environments exclude all declared credential and private variables
// across core packages, providers, speech services, secret stores, sandboxes, plugins, tools, webhooks, chat apps, and installed
// extensions, while preserving open and user variables.
func TestNoCommandGetsWhatItsOwnersKeep(t *testing.T) {
	root := t.TempDir()
	// Isolate the test from host user, desktop, icebath, and managed directories.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := Compose(ctx, end, cfg)
	// The composed program stops however the test ends, within a bound.
	t.Cleanup(func() {
		within(t, "Stop()", func() {
			if err := made.Stop(); err != nil {
				t.Errorf("Stop() failed: %v", err)
			}
		})
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}

	// Environment variables read by icebath, grouped by owning subsystem.
	kept := map[string][]string{
		"core packages": {"GH_TOKEN", "GITHUB_TOKEN", "ICEBATH_GITHUB_TOKEN", "OPENAI_API_KEY", "SUDO_PASSWORD",
			config.SigninVariable, serverconfig.APIKeyVariable, serverconfig.TokenVariable, monitoringconfig.TokenVariable},
		"model provider": {"OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENROUTER_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY",
			"ANTHROPIC_TOKEN", "GOOGLE_API_KEY", "DEEPSEEK_API_KEY", "FIREWORKS_API_KEY", "XAI_API_KEY", "QWEN_API_KEY", "COPILOT_GITHUB_TOKEN",
			"COPILOT_API_BASE_URL", "AWS_BEARER_TOKEN_BEDROCK"},
		"speech service": {"MISTRAL_API_KEY", "GROQ_API_KEY"},
		"sandbox credentials": {"VERCEL_OIDC_TOKEN", "VERCEL_TOKEN", "VERCEL_PROJECT_ID", "VERCEL_TEAM_ID",
			"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET", "DAYTONA_API_KEY"},
		"secret settings": {"PERPLEXITY_API_KEY", "PARALLEL_API_KEY", "FIRECRAWL_API_KEY", "ICEBATH_LANGFUSE_SECRET_KEY",
			"CAMOFOX_API_KEY", "MSGRAPH_CLIENT_SECRET", "MSGRAPH_WEBHOOK_CLIENT_STATE", "EMAIL_PASSWORD", "HASS_TOKEN", "FEISHU_ENCRYPT_KEY",
			"FEISHU_VERIFICATION_TOKEN", "TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"},
		"chat app private settings": {"TELEGRAM_HOME_CHANNEL", "DISCORD_HOME_CHANNEL", "SLACK_HOME_CHANNEL",
			"SIGNAL_HOME_CHANNEL", "WHATSAPP_ENABLED", "DISCORD_AUTO_THREAD", "DISCORD_REQUIRE_MENTION", "SLACK_ALLOWED_USERS",
			"WHATSAPP_ALLOWED_USERS", "SIGNAL_ALLOWED_USERS", "SIGNAL_GROUP_ALLOWED_USERS", "GATEWAY_ALLOWED_USERS", "GATEWAY_ALLOW_ALL_USERS",
			"SIGNAL_HTTP_URL", "SIGNAL_ACCOUNT", "SIGNAL_IGNORE_STORIES", "WHATSAPP_MODE", "EMAIL_ADDRESS", "EMAIL_IMAP_HOST", "EMAIL_SMTP_HOST",
			"HASS_URL"},
		"plugins": {"VERTEX_CREDENTIALS_PATH", "GOOGLE_APPLICATION_CREDENTIALS", "TOGETHER_API_KEY", "FIRECRAWL_API_URL",
			"GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY_PATH", "GITHUB_APP_INSTALLATION_ID", "ICEBATH_LANGFUSE_PUBLIC_KEY",
			"ICEBATH_LANGFUSE_BASE_URL", "CAMOFOX_URL"},
		// Langfuse aliases, wire-swapped egress proxy keys, and secret store / 1Password vault unlock tokens.
		"plugin aliases": {"LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY", "LANGFUSE_BASE_URL", "LANGFUSE_HOST",
			"AZURE_OPENAI_API_KEY", "GEMINI_API_KEY"},
		"secret store": {"OP_SERVICE_ACCOUNT_TOKEN", "BWS_ACCESS_TOKEN"},
		// Chat app settings withheld from child commands.
		"chat app settings": {"A2A_AGENT_NAME", "A2A_ALLOW_ALL_USERS", "A2A_BEARER_TOKEN", "A2A_HOST", "A2A_PEER_TOKENS",
			"A2A_PORT", "A2A_PUSH_SECRET", "BLUEBUBBLES_PASSWORD", "BLUEBUBBLES_SEND_READ_RECEIPTS", "BLUEBUBBLES_SERVER_URL",
			"BLUEBUBBLES_WEBHOOK_PATH", "BUZZ_AUTH_TAG", "BUZZ_CHANNELS", "BUZZ_CLI_PATH", "BUZZ_CREDENTIALS_FILE", "BUZZ_POLL_INTERVAL",
			"BUZZ_PRIVATE_KEY", "BUZZ_RELAY_URL", "BUZZ_TRANSPORT", "DINGTALK_CLIENT_ID", "DINGTALK_CLIENT_SECRET", "EMAIL_AUTHSERV_ID",
			"EMAIL_SMTP_PORT", "FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_DOMAIN", "GOOGLE_CHAT_HTTP_EVENTS_AUDIENCE",
			"GOOGLE_CHAT_HTTP_EVENTS_SERVICE_ACCOUNT_EMAIL", "GOOGLE_CHAT_PROJECT_ID", "GOOGLE_CHAT_SERVICE_ACCOUNT_JSON",
			"GOOGLE_CHAT_SUBSCRIPTION_NAME", "IRC_CHANNEL", "IRC_NICKNAME", "IRC_NICKSERV_PASSWORD", "IRC_PORT", "IRC_SERVER",
			"IRC_SERVER_PASSWORD", "IRC_USE_TLS", "LINE_CHANNEL_ACCESS_TOKEN", "LINE_CHANNEL_SECRET", "LINE_PUBLIC_URL",
			"LINE_SLOW_RESPONSE_THRESHOLD", "MATRIX_ACCESS_TOKEN", "MATRIX_DEVICE_ID", "MATRIX_HOMESERVER", "MATRIX_PASSWORD",
			"MATRIX_RECOVERY_KEY", "MATRIX_USER_ID", "MATTERMOST_TOKEN", "MATTERMOST_URL", "NTFY_MARKDOWN", "NTFY_PUBLISH_TOPIC",
			"NTFY_SERVER_URL", "NTFY_TOKEN", "NTFY_TOPIC", "PHOTON_DASHBOARD_HOST", "PHOTON_MARKDOWN", "PHOTON_NODE_BIN", "PHOTON_PROJECT_ID",
			"PHOTON_PROJECT_SECRET", "PHOTON_READ_RECEIPTS", "PHOTON_SIDECAR_AUTOSTART", "PHOTON_SIDECAR_PORT", "PHOTON_SIDECAR_TOKEN",
			"PHOTON_SPECTRUM_HOST", "PHOTON_TELEMETRY", "QQ_APP_ID", "QQ_CLIENT_SECRET", "QQ_SANDBOX", "SIMPLEX_AUTO_ACCEPT", "SIMPLEX_WS_URL",
			"TEAMS_CLIENT_ID", "TEAMS_CLIENT_SECRET", "TEAMS_TENANT_ID", "TELEGRAM_PROXY", "TELEGRAM_WEBHOOK_SECRET", "TWILIO_ACCOUNT_SID",
			"TWILIO_AUTH_TOKEN", "TWILIO_PHONE_NUMBER", "WECOM_BOT_ID", "WECOM_CALLBACK_AGENT_ID", "WECOM_CALLBACK_CORP_ID",
			"WECOM_CALLBACK_CORP_SECRET", "WECOM_CALLBACK_ENCODING_AES_KEY", "WECOM_CALLBACK_TOKEN", "WECOM_SECRET", "WECOM_WEBSOCKET_URL",
			"WEIXIN_ACCOUNT_ID", "WEIXIN_BASE_URL", "WEIXIN_CDN_BASE_URL", "WEIXIN_TOKEN", "WHATSAPP_CLOUD_ACCESS_TOKEN",
			"WHATSAPP_CLOUD_API_VERSION", "WHATSAPP_CLOUD_APP_SECRET", "WHATSAPP_CLOUD_PHONE_NUMBER_ID", "WHATSAPP_CLOUD_VERIFY_TOKEN",
			"WHATSAPP_CLOUD_WABA_ID", "WHATSAPP_CLOUD_WEBHOOK_PATH", "YUANBAO_APP_ID", "YUANBAO_APP_SECRET", "YUANBAO_BOT_ID"},
		// Tool and memory service keys withheld from child commands.
		"tools and memory services": {"BROWSERBASE_API_KEY", "BROWSERBASE_PROJECT_ID", "BROWSER_USE_API_KEY",
			"FIRECRAWL_BROWSER_TTL", "SEARXNG_URL", "BRAVE_SEARCH_API_KEY", "EXA_API_KEY", "TAVILY_API_KEY", "KEENABLE_API_KEY", "FAL_KEY",
			"KREA_API_KEY", "TEAMS_GRAPH_ACCESS_TOKEN", "ELEVENLABS_API_KEY", "VOICE_TOOLS_OPENAI_KEY", "PORCUPINE_ACCESS_KEY", "BRV_API_KEY",
			"RETAINDB_API_KEY", "RETAINDB_BASE_URL"},
		// Webhook switch and secret withheld from child commands.
		"webhooks": {"WEBHOOK_ENABLED", "WEBHOOK_SECRET"},
	}
	// Extension kinds with private environment variables withheld from child commands.
	private := map[string]bool{}
	for _, spec := range []proto.Message{&protocolv1.ChatApp{}, &protocolv1.ModelProvider{}, &protocolv1.SignInMethod{},
		&protocolv1.PasswordManager{}, &protocolv1.BrowserService{}, &protocolv1.MemoryProvider{}, &protocolv1.ApprovalTransport{},
		&protocolv1.Middleware{}, &protocolv1.WebBackend{}, &protocolv1.SecretStore{}, &protocolv1.ImageService{}, &protocolv1.VideoService{},
		&protocolv1.Voice{}, &protocolv1.Recognizer{}, &protocolv1.WakeEngine{}, &computerusev1.Driver{}} {
		private[extensions.KindOf(spec)] = true
	}
	brought := map[string]bool{}
	for _, kind := range made.ex.Kinds() {
		brought[kind.Name()] = true
		if kind.Private != private[kind.Name()] {
			t.Errorf("extension kind %s Private = %v, want %v", kind.Noun, kind.Private, private[kind.Name()])
		}
	}
	for name := range private {
		if !brought[name] {
			t.Errorf("composed program does not register extension kind %s", name)
		}
	}
	// Installed disabled extensions withhold declared private variables while allowing explicitly open and shared system variables.
	declaring := "installed extension"
	manifests := map[string]string{"pigeon-post": "name: pigeon-post\nneeds: [PIGEON_POST_TOKEN]\noptional:\n  - PIGEON_POST_ROOST\n" +
		"  - name: PIGEON_POST_CLI\n    private: false\n  - GOOGLE_CLOUD_PROJECT\n  - RAFT_PROFILE\n  - PATH\n  - NODE_OPTIONS\n" +
		"settings:\n  - key: ring\n    env: PIGEON_POST_RING\ngrants:\n  kinds: [chats]\n"}
	kept[declaring] = []string{"PIGEON_POST_TOKEN", "PIGEON_POST_ROOST", "PIGEON_POST_RING"}
	extended := map[string]string{"PIGEON_POST_CLI": "pigeon CLI"}
	for _, kind := range made.ex.Kinds() {
		name := "sample-" + kind.Grant
		if _, done := manifests[name]; kind.Grant == "" || done {
			continue
		}
		variable := "SAMPLE_" + strings.ToUpper(kind.Grant) + "_SETTING"
		manifests[name] = "name: " + name + "\nneeds: [" + variable + "]\ngrants:\n  kinds: [" + kind.Grant + "]\n"
		if private[kind.Name()] {
			kept[declaring] = append(kept[declaring], variable)
		} else {
			extended[variable] = "set for " + kind.Noun
		}
	}
	for name, manifest := range manifests {
		dir := filepath.Join(extensions.Folder(cfg), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, extensions.ManifestFile), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"PATH", "NODE_OPTIONS", "GOOGLE_CLOUD_PROJECT", "RAFT_PROFILE", "PIGEON_POST_CLI"} {
		if slices.Contains(made.tm.Withholds(cfg), name) {
			t.Errorf("installed extension unexpectedly withheld open variable %s", name)
		}
	}
	// Collect variables declared directly by subsystems.
	kept["provider credential env"] = made.p.Registry.CredentialEnv()
	kept["speech credential env"] = made.sp.CredentialEnv(cfg)
	kept["secret store credential env"] = made.sc.CredentialEnv(cfg)
	kept["terminal withheld env"] = made.tm.Withholds(cfg)
	var credentials, declared []string
	for _, backend := range made.tm.Of(cfg) {
		credentials = append(credentials, backend.Secrets...)
	}
	kept["sandbox credential env"] = credentials
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				declared = append(declared, setting.Env...)
			}
		}
	}
	kept["secret or private settings"] = declared
	// Verify dynamically generated chat app enable, home, and access env vars.
	var apps []string
	for _, platform := range made.gw.Platforms(cfg) {
		section := gatewayconfig.Platform(platform.Name)
		for _, key := range []string{gatewayconfig.Enabled(platform.Name), gatewayconfig.Home(platform.Name),
			accessconfig.Of(section, accessconfig.AllowFrom), accessconfig.Of(section, accessconfig.AllowEveryone),
			accessconfig.Of(section, accessconfig.BlockFrom), accessconfig.Of(section, accessconfig.GroupAllowFrom)} {
			if _, setting, ok := cfg.Setting(key); ok {
				apps = append(apps, setting.Env...)
			}
		}
	}
	for _, name := range []string{"MATRIX_HOME_CHANNEL", "TELEGRAM_ALLOWED_USERS"} {
		if !slices.Contains(apps, name) {
			t.Errorf("chat app settings do not include %s", name)
		}
	}
	kept["chat app access and channel settings"] = append(apps, "MATRIX_HOME_CHANNEL", "TELEGRAM_ALLOWED_USERS")
	// Include all variables from every chat app section except explicitly supplied or open variables.
	supplied, open := made.tm.Supplies(cfg), map[string]bool{"GOOGLE_CLOUD_PROJECT": true}
	var sections []string
	for _, platform := range made.gw.Platforms(cfg) {
		section, ok := cfg.Section(gatewayconfig.Platform(platform.Name))
		if !ok {
			t.Errorf("chat app %s is missing a config section", platform.Name)
			continue
		}
		for _, setting := range section.Settings {
			for _, variable := range setting.Env {
				if _, handed := supplied[variable]; !handed && !open[variable] {
					sections = append(sections, variable)
				}
			}
		}
	}
	for _, name := range []string{"A2A_ALLOW_ALL_USERS", "RAFT_CHANNEL_TOKEN", "GOOGLE_CHAT_PROJECT_ID", "HASS_WATCH_DOMAINS"} {
		if !slices.Contains(sections, name) {
			t.Errorf("chat app section settings do not include %s", name)
		}
	}
	if _, handed := supplied["RAFT_PROFILE"]; !handed {
		t.Error("terminal supplies do not include RAFT_PROFILE")
	}
	kept["chat app section settings"] = sections

	var listed []string
	for owner, names := range kept {
		for _, name := range names {
			if !config.EnvName(name) {
				t.Errorf("%s listed invalid env name %q", owner, name)
				continue
			}
			t.Setenv(name, "value of "+name)
			listed = append(listed, name)
		}
	}
	// Variables that must pass through to child commands: terminal-supplied, shared user vars, undeclared sidecar vars, and user tool tokens.
	own := map[string]string{"RAFT_PROFILE": "agent-profile", "GOOGLE_CLOUD_PROJECT": "user-project",
		"PHOTON_STREAM_PROBE_COOLDOWN_MS": "60000", "CLAUDE_CODE_OAUTH_TOKEN": "sign-in"}
	// Merge open and non-private extension variables.
	maps.Copy(own, extended)
	for name, value := range own {
		if slices.Contains(listed, name) {
			t.Errorf("%s is unexpectedly withheld from child commands", name)
		}
		t.Setenv(name, value)
	}
	// Undeclared API key used to test explicit passthrough filtering.
	t.Setenv("SAMPLE_PLAIN_API_KEY", "plain key")
	// Clear host passthrough env vars before constructing the test config layer.
	_, passthrough, ok := cfg.Setting(terminalconfig.EnvPassthrough)
	if !ok {
		t.Fatalf("composed program missing setting %s", terminalconfig.EnvPassthrough)
	}
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	// Configure passthrough with all withheld names plus SAMPLE_PLAIN_API_KEY.
	listing := cfg.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: append(slices.Clone(listed), "SAMPLE_PLAIN_API_KEY")}})

	absent := func(where string, got map[string]string) {
		t.Helper()
		for owner, names := range kept {
			for _, name := range names {
				if value, ok := got[name]; ok {
					t.Errorf("%s leaked %s=%q owned by %s", where, name, value, owner)
				}
			}
		}
	}
	holds := func(where string, got, want map[string]string) {
		t.Helper()
		for name, value := range want {
			if got[name] != value {
				t.Errorf("%s has %s=%q, want %q", where, name, got[name], value)
			}
		}
	}

	// Without passthrough, commands receive only open/user variables and not withheld or undeclared keys.
	bare := made.tm.ChildEnv(cfg, nil)
	absent("child env without passthrough", bare)
	holds("child env without passthrough", bare, own)
	if value, ok := bare["SAMPLE_PLAIN_API_KEY"]; ok {
		t.Errorf("child env leaked unlisted key SAMPLE_PLAIN_API_KEY=%q", value)
	}

	// Passthrough permits undeclared keys while still blocking withheld variables.
	passed := made.tm.Passthrough(listing)
	for _, name := range listed {
		if passed[name] {
			t.Errorf("Passthrough() unexpectedly allowed withheld variable %s", name)
		}
	}
	if !passed["SAMPLE_PLAIN_API_KEY"] {
		t.Errorf("Passthrough() = %v, want SAMPLE_PLAIN_API_KEY", slices.Sorted(maps.Keys(passed)))
	}
	with := made.tm.ChildEnv(listing, nil)
	absent("child env with passthrough", with)
	holds("child env with passthrough", with, own)
	holds("child env with passthrough", with, map[string]string{"SAMPLE_PLAIN_API_KEY": "plain key"})

	// Remote sandboxes receive forwarded undeclared keys while still excluding withheld variables.
	forwarded := made.tm.Forwarded(listing)
	absent("forwarded sandbox env", forwarded)
	holds("forwarded sandbox env", forwarded, map[string]string{"SAMPLE_PLAIN_API_KEY": "plain key"})
}
