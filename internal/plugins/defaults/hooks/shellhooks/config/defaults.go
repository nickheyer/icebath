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
		About:  "Your commands and web addresses that hear of agent events",
		Order:  10,
		Settings: []config.Setting{
			{Key: Events, Title: "Hooks", About: "Commands that run when the agent acts, listed by event.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Entry: &config.Entry{Noun: "event", Name: "Event", Names: pointOptions, Fields: []config.Setting{
					{Title: "Hooks", About: "The hooks that run on this event.", Default: []any{}, Entry: &config.Entry{Noun: "hook", Fields: hookFields()}},
				}}},
			{Key: Outbound, Title: "Webhooks", About: "Web addresses that agent events are posted to.", Slash: "hooks", Default: map[string]any{},
				Custom: true, Entry: &config.Entry{Noun: "webhook", Fields: webhookFields()}},
			{Key: AutoAccept, Title: "Run without asking", About: "Run every hook without asking you first.",
				Help: "Hooks run commands on your computer, so turn this on only for settings you trust.", Default: false,
				Env: []string{"ICEBATH_ACCEPT_HOOKS"}},
			{Key: Folders, Title: "Hook folders", About: "Run the hooks that folders dropped in a hooks folder declare.",
				Help:    "Each folder holds a HOOK.yaml that names its events and command. One that is new or changed runs once you allow it.",
				Default: true},
			{Key: FoldersOff, Title: "Folders turned off", About: "Hook folders that are kept and do not run.", Default: []string{},
				Split: config.SplitLines, Advanced: true},
		},
	}})
}

// HookTitle returns the title of the hook field the key names.
func HookTitle(key string) string { return titleIn(hookFields(), key) }

// WebhookTitle returns the title of the webhook field the key names.
func WebhookTitle(key string) string { return titleIn(webhookFields(), key) }

func titleIn(fields []config.Setting, key string) string {
	for _, field := range fields {
		if field.Key == key {
			return field.Title
		}
	}
	return key
}

// Fields of one hook, as an event's list of hooks holds them
func hookFields() []config.Setting {
	return []config.Setting{
		{Key: Command, Title: "Command", About: "The command that runs.", Help: "It reads what happened as JSON on its input.", Default: "", Need: true},
		{Key: Matcher, Title: "Tools", About: "The tools the command runs for, as a pattern of their names.",
			Help: "Only the events before and after a tool runs use it.", Default: "", Empty: true, Picks: PickTools},
		{Key: Timeout, Title: "Timeout", About: "How long the command may run.", Default: HookTimeout, Counts: "seconds",
			Least: config.Num(1), Most: config.Num(MaxHookTimeout)},
		{Key: Block, Title: "Block", About: "Block the tool call when the command fails or runs out of time.",
			Help: "Only the event before a tool runs can block.", Default: false},
	}
}

// Fields of one webhook, each a row of its page
func webhookFields() []config.Setting {
	return []config.Setting{
		{Key: URL, Title: "Address", About: "The web address that events are posted to.",
			Help:    "Put a key the address holds in a variable and write ${NAME} in its place.",
			Default: "", Need: true, Starts: []string{"https://", "http://"}},
		{Key: Posted, Title: "Events", About: "The events that are posted to the address.", Default: []string{}, Options: pointOptions, Need: true},
		{Key: Name, Title: "Name", About: "The name the webhook is listed by.", Default: "", Empty: true},
		{Key: Matcher, Title: "Tools", About: "The tools it posts for, as a pattern of their names.",
			Help: "Only the events before and after a tool runs use it.", Default: "", Empty: true, Picks: PickTools},
		{Key: Timeout, Title: "Timeout", About: "How long one post may take.", Default: PostTimeout, Counts: "seconds",
			Least: config.Num(1), Most: config.Num(MaxPostTimeout)},
		{Key: Secret, Title: "Secret", About: "The secret that posts are signed with.",
			Help: "The address can check each post with it. The secret in the environment variable set under Variable wins over this one.", Default: "", Secret: true},
		{Key: SecretEnv, Title: "Variable", About: "The environment variable that holds the secret that posts are signed with.",
			Default: "", Empty: true},
	}
}
