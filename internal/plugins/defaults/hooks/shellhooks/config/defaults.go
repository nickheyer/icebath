package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: hooksconfig.Key,
		Into:   hooksconfig.Key,
		Title:  "Shell hooks",
		About:  "Shell commands and webhooks triggered by agent events",
		Order:  10,
		Settings: []config.Setting{
			{Key: Events, Title: "Hooks", About: "Commands to run for each agent event.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Entry: &config.Entry{Noun: "event", Name: "Event", Names: pointOptions, Fields: []config.Setting{
					{Title: "Hooks", About: "Hooks to run for this event.", Default: []any{}, Entry: &config.Entry{Noun: "hook", Fields: hookFields()}},
				}}},
			{Key: Outbound, Title: "Webhooks", About: "URLs to receive agent events.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Entry: &config.Entry{Noun: "webhook", Fields: webhookFields()}},
			{Key: AutoAccept, Title: "Automatic approval", About: "Run hooks without approval prompts.",
				Help: "Hooks execute local commands. Enable only for trusted hook configurations.", Default: false,
				Env: []string{"ICEBATH_ACCEPT_HOOKS"}},
			{Key: Folders, Title: "Hook folders", About: "Load hooks from subfolders of the hooks folder.",
				Help:    "Each folder contains a HOOK.yaml with events and a command. New or changed hooks require approval.",
				Default: true},
			{Key: FoldersOff, Title: "Disabled folders", About: "Hook folders to keep disabled.", Default: []string{},
				Split: config.SplitLines, Advanced: true},
		},
	}})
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
			Help: "Applies only to events before and after tool calls.", Default: "", Empty: true, Picks: PickTools},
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
			Help: "Applies only to events before and after tool calls.", Default: "", Empty: true, Picks: PickTools},
		{Key: Timeout, Title: "Timeout", About: "Maximum time for a webhook request.", Default: PostTimeout, Counts: "seconds",
			Least: config.Num(1), Most: config.Num(MaxPostTimeout)},
		{Key: Secret, Title: "Secret", About: "Secret for signing webhook requests.",
			Help: "Receivers can verify request signatures with this secret. The environment variable under Variable takes precedence.", Default: "", Secret: true},
		{Key: SecretEnv, Title: "Variable", About: "Environment variable containing the signing secret.",
			Default: "", Empty: true},
	}
}
