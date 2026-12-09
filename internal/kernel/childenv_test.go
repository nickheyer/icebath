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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What no command gets is what its owner declares, and over the program as it is composed that keeps from every command each variable
// the terminal once kept by a fixed list and each one upstream keeps from commands that icebath reads, with a passthrough list that names
// them all: what core packages read themselves, and the keys, addresses, ids and lists of the providers, the speech services, the secret
// stores, the sandboxes, the plugins, the tools and services upstream counts as tools, the webhooks and every chat app, each variable of
// every chat app's section among them. The same list still gives a key that nothing declares, and a command still gets the variable of a
// chat app that a registrant of the terminal hands it, the one of Google Cloud that programs of the user's own read as Google Chat does, a
// variable a chat app's own program reads that no setting declares, and the token a program of the user's own keeps its sign-in in. An
// extension installed in the profile keeps what it declares as its own while it brings a kind whose variables are icebath's alone, and
// leaves to commands what it declares open and what icebath declares itself
func TestNoCommandGetsWhatItsOwnersKeep(t *testing.T) {
	root := t.TempDir()
	// The test reads and writes nothing that belongs to the user who runs it: not their home, their desktop folders, their icebath
	// folder or the administrator's folder
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := ComposeHeadless(ctx, end, cfg)
	defer func() {
		if err := made.Stop(); err != nil {
			t.Errorf("the composed program did not close cleanly: %v", err)
		}
	}()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}

	// Every variable the fixed list held that icebath still reads, by what keeps it from commands now
	kept := map[string][]string{
		"the core packages that read it themselves": {"GH_TOKEN", "GITHUB_TOKEN", "ICEBATH_GITHUB_TOKEN", "OPENAI_API_KEY", "SUDO_PASSWORD",
			config.SigninVariable, serverconfig.APIKeyVariable, monitoringconfig.TokenVariable},
		"the provider that reads it": {"OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENROUTER_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY",
			"ANTHROPIC_TOKEN", "GOOGLE_API_KEY", "DEEPSEEK_API_KEY", "FIREWORKS_API_KEY", "XAI_API_KEY", "QWEN_API_KEY", "COPILOT_GITHUB_TOKEN",
			"COPILOT_API_BASE_URL", "COPILOT_ACP_BASE_URL", "AWS_BEARER_TOKEN_BEDROCK"},
		"the speech service that reads it": {"MISTRAL_API_KEY", "GROQ_API_KEY"},
		"the sandbox that has it among its credentials": {"VERCEL_OIDC_TOKEN", "VERCEL_TOKEN", "VERCEL_PROJECT_ID", "VERCEL_TEAM_ID",
			"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET", "DAYTONA_API_KEY"},
		"the secret setting that reads it": {"PERPLEXITY_API_KEY", "PARALLEL_API_KEY", "FIRECRAWL_API_KEY", "ICEBATH_LANGFUSE_SECRET_KEY",
			"CAMOFOX_API_KEY", "MSGRAPH_CLIENT_SECRET", "MSGRAPH_WEBHOOK_CLIENT_STATE", "EMAIL_PASSWORD", "HASS_TOKEN", "FEISHU_ENCRYPT_KEY",
			"FEISHU_VERIFICATION_TOKEN", "TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"},
		"the private setting of the chat apps that reads it": {"TELEGRAM_HOME_CHANNEL", "DISCORD_HOME_CHANNEL", "SLACK_HOME_CHANNEL",
			"SIGNAL_HOME_CHANNEL", "WHATSAPP_ENABLED", "DISCORD_AUTO_THREAD", "DISCORD_REQUIRE_MENTION", "SLACK_ALLOWED_USERS",
			"WHATSAPP_ALLOWED_USERS", "SIGNAL_ALLOWED_USERS", "SIGNAL_GROUP_ALLOWED_USERS", "GATEWAY_ALLOWED_USERS", "GATEWAY_ALLOW_ALL_USERS",
			"SIGNAL_HTTP_URL", "SIGNAL_ACCOUNT", "SIGNAL_IGNORE_STORIES", "WHATSAPP_MODE", "EMAIL_ADDRESS", "EMAIL_IMAP_HOST", "EMAIL_SMTP_HOST",
			"HASS_URL"},
		"the plugin that keeps it": {"VERTEX_CREDENTIALS_PATH", "GOOGLE_APPLICATION_CREDENTIALS", "TOGETHER_API_KEY", "FIRECRAWL_API_URL",
			"GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY_PATH", "GITHUB_APP_INSTALLATION_ID", "ICEBATH_LANGFUSE_PUBLIC_KEY",
			"ICEBATH_LANGFUSE_BASE_URL", "CAMOFOX_URL"},
		// Beyond the fixed list: the other names of the Langfuse settings, the keys the egress proxy swaps on the wire that the list never
		// named, and the tokens the secret stores and the 1Password vault unlock with
		"the plugin that keeps it under another name": {"LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY", "LANGFUSE_BASE_URL", "LANGFUSE_HOST",
			"AZURE_OPENAI_API_KEY", "GEMINI_API_KEY"},
		"the secret store that unlocks with it": {"OP_SERVICE_ACCOUNT_TOKEN", "BWS_ACCESS_TOKEN"},
		// Beyond the fixed list, what upstream keeps from commands as the variables its chat apps declare: those of the apps' own settings
		// that icebath reads, from A2A to Yuanbao
		"the chat app whose own setting reads it": {"A2A_AGENT_NAME", "A2A_ALLOW_ALL_USERS", "A2A_BEARER_TOKEN", "A2A_HOST", "A2A_PEER_TOKENS",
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
		// What upstream keeps from commands as the variables of its tools, and the keys and addresses of its memory services that icebath reads
		"the tool or the service whose setting reads it": {"BROWSERBASE_API_KEY", "BROWSERBASE_PROJECT_ID", "BROWSER_USE_API_KEY",
			"FIRECRAWL_BROWSER_TTL", "SEARXNG_URL", "BRAVE_SEARCH_API_KEY", "EXA_API_KEY", "TAVILY_API_KEY", "KEENABLE_API_KEY", "FAL_KEY",
			"KREA_API_KEY", "TEAMS_GRAPH_ACCESS_TOKEN", "ELEVENLABS_API_KEY", "VOICE_TOOLS_OPENAI_KEY", "PORCUPINE_ACCESS_KEY", "BRV_API_KEY",
			"RETAINDB_API_KEY", "RETAINDB_BASE_URL"},
		// Upstream keeps the webhook platform's switch and secret from commands as the variables of a chat app
		"the webhooks that read it": {"WEBHOOK_ENABLED", "WEBHOOK_SECRET"},
	}
	// Every kind an extension may bring whose variables are icebath's alone, as those of icebath's own of the kind are, and no other: the
	// chat apps, providers, sign-ins, password managers, browsers, memory services, approval channels and middlewares of extensions, and
	// their web backends, secret stores, image and video services, voices, recognizers and wake engines
	private := map[string]bool{}
	for _, spec := range []proto.Message{&protocolv1.ChatApp{}, &protocolv1.ModelProvider{}, &protocolv1.SignInMethod{},
		&protocolv1.PasswordManager{}, &protocolv1.BrowserService{}, &protocolv1.MemoryProvider{}, &protocolv1.ApprovalTransport{},
		&protocolv1.Middleware{}, &protocolv1.WebBackend{}, &protocolv1.SecretStore{}, &protocolv1.ImageService{}, &protocolv1.VideoService{},
		&protocolv1.Voice{}, &protocolv1.Recognizer{}, &protocolv1.WakeEngine{}} {
		private[extensions.KindOf(spec)] = true
	}
	brought := map[string]bool{}
	for _, kind := range made.ex.Kinds() {
		brought[kind.Name()] = true
		if kind.Private != private[kind.Name()] {
			t.Errorf("the extensions' kind %s keeps its variables from commands: %v, want %v", kind.Noun, kind.Private, private[kind.Name()])
		}
	}
	for name := range private {
		if !brought[name] {
			t.Errorf("no extension of the composed program can bring %s", name)
		}
	}
	// Extensions installed in the profile, none of them on. A chat app's keeps from every command the variables it needs, reads when they
	// are set and has a setting read, but for one it declares open and those icebath declares itself: Google Cloud's project that a fixed
	// setting leaves to commands, the profile Raft hands them, the variable every program needs and the options Node takes. One extension of
	// each other kind of trust keeps the variable it needs while the kind's variables are icebath's alone, and leaves it to commands while
	// they are not
	declaring := "the installed extension that declares it as its own"
	manifests := map[string]string{"pigeon-post": "name: pigeon-post\nneeds: [PIGEON_POST_TOKEN]\noptional:\n  - PIGEON_POST_ROOST\n" +
		"  - name: PIGEON_POST_CLI\n    private: false\n  - GOOGLE_CLOUD_PROJECT\n  - RAFT_PROFILE\n  - PATH\n  - NODE_OPTIONS\n" +
		"settings:\n  - key: ring\n    env: PIGEON_POST_RING\ngrants:\n  kinds: [chats]\n"}
	kept[declaring] = []string{"PIGEON_POST_TOKEN", "PIGEON_POST_ROOST", "PIGEON_POST_RING"}
	extended := map[string]string{"PIGEON_POST_CLI": "the pigeon's own program"}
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
			extended[variable] = "set for the " + kind.Noun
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
			t.Errorf("an installed extension keeps %s from every command, which it does not own or declares open", name)
		}
	}
	// What the owners of the program declare, read from the owners themselves, so a name none of the lists above has is kept as well
	kept["the provider that reads its key, address or headers from it"] = made.p.Registry.CredentialEnv()
	kept["the speech service that reads its key from it"] = made.sp.CredentialEnv(cfg)
	kept["the secret store that unlocks with it as the profile names it"] = made.sc.CredentialEnv(cfg)
	kept["the registrant of the terminal that withholds it"] = made.tm.Withholds(cfg)
	var credentials, declared []string
	for _, backend := range made.tm.Of(cfg) {
		credentials = append(credentials, backend.Secrets...)
	}
	kept["the sandbox that declares it among its credentials"] = credentials
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Private {
				declared = append(declared, setting.Env...)
			}
		}
	}
	kept["the secret or private setting that reads it"] = declared
	// The gateway names the variables of every chat app's switch, home chat and lists of who may write after the app, so no fixed list
	// can name them all: the rule reaches each app there is, Matrix and Telegram among them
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
			t.Errorf("no chat app setting reads %s, which the gateway names after its app", name)
		}
	}
	kept["the private setting of the chat app named after it"] = append(apps, "MATRIX_HOME_CHANNEL", "TELEGRAM_ALLOWED_USERS")
	// Every variable of every chat app's section is kept, whichever setting of the app reads it, but for one a registrant of the terminal
	// hands the commands itself, as Raft hands them the profile the agent runs the raft program as, and Google Cloud's project, which
	// programs of the user's own read as Google Chat does after its own. The setting that leaves Google Cloud's project open keeps Google
	// Chat's own variable beside it all the same
	supplied, open := made.tm.Supplies(cfg), map[string]bool{"GOOGLE_CLOUD_PROJECT": true}
	var sections []string
	for _, platform := range made.gw.Platforms(cfg) {
		section, ok := cfg.Section(gatewayconfig.Platform(platform.Name))
		if !ok {
			t.Errorf("the chat app %s has no section of settings", platform.Name)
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
			t.Errorf("no chat app's section reads %s", name)
		}
	}
	if _, handed := supplied["RAFT_PROFILE"]; !handed {
		t.Error("no registrant of the terminal hands commands RAFT_PROFILE, the profile they run the raft program as")
	}
	kept["the section of the chat app that reads it"] = sections

	var listed []string
	for owner, names := range kept {
		for _, name := range names {
			if !config.EnvName(name) {
				t.Errorf("%s keeps %q, which can't be the name of a variable", owner, name)
				continue
			}
			t.Setenv(name, "value of "+name)
			listed = append(listed, name)
		}
	}
	// The profile Raft hands the commands, which run the raft program as it, Google Cloud's project, which programs of the user's own read
	// too, a variable the Photon sidecar reads that no setting declares, which reaches the sidecar and commands alike as nothing keeps it,
	// and the sign-in token a coding program of the user's own keeps, which is that program's and never icebath's
	own := map[string]string{"RAFT_PROFILE": "agent-profile", "GOOGLE_CLOUD_PROJECT": "project-of-the-user",
		"PHOTON_STREAM_PROBE_COOLDOWN_MS": "60000", "CLAUDE_CODE_OAUTH_TOKEN": "sign-in"}
	// The variable the chat app's extension declares open, and those of the extensions of a kind whose variables stay the user's
	maps.Copy(own, extended)
	for name, value := range own {
		if slices.Contains(listed, name) {
			t.Errorf("%s is kept from every command, and the program that reads it never finds it there", name)
		}
		t.Setenv(name, value)
	}
	// A key that nothing declares
	t.Setenv("SAMPLE_PLAIN_API_KEY", "plain key")
	// The passthrough list is the one of the profile's settings alone, never one the variables of whoever runs the test set
	_, passthrough, ok := cfg.Setting(terminalconfig.EnvPassthrough)
	if !ok {
		t.Fatalf("the composed program does not know the setting %s", terminalconfig.EnvPassthrough)
	}
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	// The profile's passthrough list names every one of them and the key that nothing declares
	listing := cfg.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: append(slices.Clone(listed), "SAMPLE_PLAIN_API_KEY")}})

	absent := func(where string, got map[string]string) {
		t.Helper()
		for owner, names := range kept {
			for _, name := range names {
				if value, ok := got[name]; ok {
					t.Errorf("%s has %s=%q, which %s keeps from every command", where, name, value, owner)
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

	// Without the list a command gets the variables no owner keeps and the user's own sign-in, and neither what the owners keep nor the
	// key that nothing declares
	bare := made.tm.ChildEnv(cfg, nil)
	absent("a command's environment", bare)
	holds("a command's environment", bare, own)
	if value, ok := bare["SAMPLE_PLAIN_API_KEY"]; ok {
		t.Errorf("a command got SAMPLE_PLAIN_API_KEY=%q, which no passthrough list names", value)
	}

	// The list gives the key that nothing declares and none of what the owners keep
	passed := made.tm.Passthrough(listing)
	for _, name := range listed {
		if passed[name] {
			t.Errorf("the passthrough list gives %s", name)
		}
	}
	if !passed["SAMPLE_PLAIN_API_KEY"] {
		t.Errorf("the passthrough list gives %v, want SAMPLE_PLAIN_API_KEY", slices.Sorted(maps.Keys(passed)))
	}
	with := made.tm.ChildEnv(listing, nil)
	absent("a command's environment with the list", with)
	holds("a command's environment with the list", with, own)
	holds("a command's environment with the list", with, map[string]string{"SAMPLE_PLAIN_API_KEY": "plain key"})

	// A remote sandbox is forwarded the listed key that nothing declares, and none of what the owners keep
	forwarded := made.tm.Forwarded(listing)
	absent("what a sandbox is forwarded", forwarded)
	holds("what a sandbox is forwarded", forwarded, map[string]string{"SAMPLE_PLAIN_API_KEY": "plain key"})
}
