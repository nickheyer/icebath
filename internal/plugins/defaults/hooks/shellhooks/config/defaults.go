package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Shapes: webhookShapes()})
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: hooksconfig.Key,
		Into:   hooksconfig.Key,
		Title:  "Shell hooks",
		About:  "Shell commands and webhooks triggered by agent events",
		Order:  10,
		Settings: []config.Setting{
			{Key: Events, Title: "Hooks", About: "Commands to run for each agent event.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Domain: domain("List", "Watch", "Add", "Edit", "Remove", "Allow", "Revoke", "Accept", "Test", "Check", "Match"),
				Entry: &config.Entry{Noun: "event", Name: "Event", Names: pointOptions, Fields: []config.Setting{
					{Title: "Hooks", About: "Hooks to run for this event.", Default: []any{}, Entry: &config.Entry{Noun: "hook", Fields: hookFields()}},
				}}},
			{Key: Outbound, Title: "Webhooks", About: "URLs to receive agent events.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Domain: domain("List", "Watch", "AddWebhook", "EditWebhook", "RemoveWebhook", "TestWebhook", "Match"),
				Entry: &config.Entry{Noun: "webhook", Fields: webhookFields()}},
			{Key: AutoAccept, Title: "Automatic approval", About: "Run hooks without approval prompts.",
				Help: "Hooks execute local commands. Enable only for trusted hook configurations.", Default: false,
				Env: []string{"ICEBATH_ACCEPT_HOOKS"}, Domain: domain("List", "Watch", "Accept")},
			{Key: Folders, Title: "Hook folders", About: "Load hooks from subfolders of the hooks folder.",
				Help:    "Each folder contains a HOOK.yaml with events and a command. New or changed hooks require approval.",
				Default: true, Domain: domain("List", "Watch", "AllowFolder", "RevokeFolder", "SwitchFolder", "TestFolder")},
			{Key: FoldersOff, Title: "Disabled folders", About: "Hook folders to keep disabled.", Default: []string{},
				Split: config.SplitLines, Advanced: true, Domain: domain("List", "Watch", "AllowFolder", "RevokeFolder", "SwitchFolder",
					"TestFolder")},
		},
	}})
}

// domain names HooksService and rpcs as what manages a hooks setting.
func domain(rpcs ...string) *config.Domain {
	return &config.Domain{Domain: "hooks", Service: hooksv1connect.HooksServiceName, RPCs: rpcs, Label: "Hooks"}
}

// webhookShapes describes the addresses of the services a webhook most often posts agent events to whose secret rides in the address
// itself, in its path or its host, so one is masked wherever it shows up (the settings, a chat, the logs) while the service it names
// stays readable, as the chat apps declare their own incoming webhooks (Slack, Discord, Teams): whoever reads such an address can post
// to it, or read what is posted. A Google Chat, DingTalk, WeCom or Gotify hook carries its key in a parameter whose name names one, which
// is masked anyway. An address that holds a secret in any other form is written with a ${NAME} reference, as the Address help says.
// Rocket.Chat comes before Mattermost, so an integration and its token are read as one address. The repeats are bounded, so a long
// address is read in linear time.
func webhookShapes() []config.CredentialShape {
	const host = `[^/?#\s"'<>]{1,253}`
	const port = `\.?(?::\d{1,5})?`
	const uuid = `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	return []config.CredentialShape{
		// Rocket.Chat: /hooks/<integration>/<token>.
		{Address: `(https?://` + host + `/hooks/[a-z0-9]{8,32}/)([a-z0-9]{24,64})(?![a-z0-9])`},
		// Mattermost: /hooks/<26 letters and digits>.
		{Address: `(https?://` + host + `/hooks/)([a-z0-9]{26})(?![a-z0-9])`},
		// Zapier catch and standard hooks.
		{Address: `(https?://hooks\.zapier\.com` + port + `/hooks/(?:catch|standard)/\d{1,20}/)([a-z0-9]{4,64})`},
		// Make, formerly Integromat.
		{Address: `(https?://hook\.(?:[a-z0-9-]{1,32}\.)?(?:make|integromat)\.com` + port + `/)([a-z0-9]{16,64})`},
		// IFTTT Webhooks: an event's trigger and the service's own page both carry the key.
		{Address: `(https?://maker\.ifttt\.com` + port + `/(?:trigger/[^/?#\s"'<>]{1,128}/(?:json/)?with/key|use)/)([a-z0-9_-]{8,64})`},
		// Nabu Casa cloud webhooks for Home Assistant.
		{Address: `(https?://hooks\.nabu\.casa` + port + `/)([a-z0-9_-]{16,256})`},
		// n8n production and test webhooks under the ID it gives them.
		{Address: `(https?://` + host + `/webhook(?:-test)?/)(` + uuid + `)`},
		// Pipedream: an endpoint's ID is its host.
		{Address: `(https?://)(e[no][a-z0-9]{8,40})(?=\.m\.pipedream\.net)`},
		// Feishu and Lark custom bots.
		{Address: `(https?://open\.(?:feishu\.cn|larksuite\.com)` + port + `/open-apis/bot/v2/hook/)([a-z0-9-]{16,64})`},
		// Heartbeats: Healthchecks.io check ID / ping key, and Better Stack heartbeat.
		{Address: `(https?://hc-ping\.com` + port + `/)(` + uuid + `|[a-z0-9_-]{22}(?=/))`},
		{Address: `(https?://uptime\.(?:betterstack|betteruptime)\.com` + port + `/api/v1/heartbeat/)([a-z0-9]{8,64})`},
		// webhook.site, where whoever holds the address reads every request sent to it.
		{Address: `(https?://webhook\.site` + port + `/)(` + uuid + `)`},
	}
}

// HookTitle returns the display title for a hook field key.
func HookTitle(key string) string { return titleIn(hookFields(), key) }

// WebhookTitle returns the display title for a webhook field key.
func WebhookTitle(key string) string { return titleIn(webhookFields(), key) }

func titleIn(fields []config.Setting, key string) string {
	for _, field := range fields {
		if field.Key == key {
			return field.Title
		}
	}
	return key
}

// hookFields defines the settings schema for a single hook.
func hookFields() []config.Setting {
	return []config.Setting{
		{Key: Command, Title: "Command", About: "Shell command to run.", Help: "Receives event JSON on standard input.", Default: "", Need: true},
		{Key: Matcher, Title: "Tools", About: "Tool-name pattern to match.",
			Help: "Applies only to events before and after tool calls. Leave it blank or write * to match every tool.", Default: "", Empty: true,
			Picks: PickTools},
		{Key: Timeout, Title: "Timeout", About: "Maximum command runtime.", Default: HookTimeout, Counts: "seconds",
			Least: config.Num(1), Most: config.Num(MaxHookTimeout)},
		{Key: Block, Title: "Block", About: "Block the tool call when the command fails or runs out of time.",
			Help: "Only pre-tool hooks can block a call.", Default: false},
	}
}

// webhookFields defines the settings schema for a single webhook.
func webhookFields() []config.Setting {
	return []config.Setting{
		{Key: URL, Title: "Address", About: "URL for event delivery.",
			Help:    "Use ${NAME} to reference secrets from environment variables in the URL.",
			Default: "", Need: true, Starts: []string{"https://", "http://"}},
		{Key: Posted, Title: "Events", About: "Events to deliver to this URL.", Default: []string{}, Options: pointOptions, Need: true},
		{Key: Name, Title: "Name", About: "Display name for the webhook.", Default: "", Empty: true},
		{Key: Matcher, Title: "Tools", About: "Tool-name pattern to match.",
			Help: "Applies only to events before and after tool calls. Leave it blank or write * to match every tool.", Default: "", Empty: true,
			Picks: PickTools},
		{Key: Timeout, Title: "Timeout", About: "Maximum time for a webhook request.", Default: PostTimeout, Counts: "seconds",
			Least: config.Num(1), Most: config.Num(MaxPostTimeout)},
		{Key: Secret, Title: "Secret", About: "Secret for signing webhook requests.",
			Help: "Receivers can verify request signatures with this secret. The environment variable under Variable takes precedence.", Default: "", Secret: true},
		{Key: SecretEnv, Title: "Variable", About: "Environment variable containing the signing secret.",
			Default: "", Empty: true},
	}
}
