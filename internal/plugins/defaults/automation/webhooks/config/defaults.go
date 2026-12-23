package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Webhooks",
		About: "Run the agent in response to external events",
		Group: config.GroupSessions,
		Order: 35,
		Settings: []config.Setting{
			{Key: Agent, Title: "Agent control", About: "Allow the agent to create, change, test and remove webhook routes.",
				Help: "When disabled, manage webhooks yourself in /webhooks.", Default: false},
			{Key: RateLimit, Title: "Rate", About: "Maximum events per webhook per minute. Reject excess events.",
				Default: 30, Counts: "events", Least: config.Num(1), Advanced: true},
			{Key: MaxBody, Title: "Size", About: "Maximum event payload size. Reject larger payloads.", Default: 1 << 20,
				Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: Script, Title: "Timeout", About: "Script timeout before dropping the event.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: Kept, Title: "History", About: "Received events to keep in this profile's history.", Default: 200,
				Counts: "events", Least: config.Num(10), Advanced: true},
			{Key: HeldMost, Title: "Paused queue limit", About: "Maximum events queued while paused. Refuse excess events.",
				Default: 1000, Counts: "events", Least: config.Num(1), Advanced: true},
			{Key: HeldBytes, Title: "Paused queue space", About: "Maximum disk space for events queued while paused.",
				Default: int64(256 << 20), Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: Overlap, Title: "Secret overlap", About: "Time to accept the old secret after rotation.",
				Help:    "Update the sender's secret before this window expires.",
				Default: 24 * time.Hour, Max: config.Bound(30 * 24 * time.Hour), Advanced: true},
			{Key: Routes, Title: "Declared routes", About: "Webhooks declared in settings alongside those created in /webhooks.",
				Help: "Define each route by name and webhook fields. Changes apply immediately. Routes your administrator defines cannot be changed or removed.", Default: map[string]any{}, Empty: true, Advanced: true,
				Entry: &config.Entry{Noun: "route", Fields: routeFields()}},
			{Key: Secret, Title: "Shared secret", About: "Default secret for declared routes.",
				Help: "Use ${NAME} to read a profile variable, including one supplied by a secret store.", Default: "", Secret: true,
				Empty: true, Env: []string{"WEBHOOK_SECRET"}, Advanced: true},
		},
	}, {
		Key:    ListenerKey,
		Global: true,
		Title:  "Listener",
		About:  "Shared listener for all profiles' webhook events",
		Into:   Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Receive", About: "Accept incoming webhook events.",
				Help: "Services post to individual webhook URLs. One local listener routes events to the instance running each profile.", Default: false, Env: []string{"WEBHOOK_ENABLED"},
				Private: true},
			{Key: Address, Title: "Address", About: "Local address and port for incoming events.",
				Help:    "127.x.x.x addresses accept local connections only. Use a tunnel or proxy for external events.",
				Default: DefaultAddress, Advanced: true},
			{Key: Public, Title: "Public URL", About: "Public base URL used to build webhook URLs.",
				Help: "Set it when a tunnel or a proxy forwards to icebath.", Default: "", Empty: true, Starts: []string{"http://", "https://"},
				Advanced: true},
		},
	}})
}

// routeFields returns the configuration fields for a declared webhook route.
func routeFields() []config.Setting {
	return []config.Setting{
		{Key: "description", Title: "About", About: "Description for your reference.", Default: "", Empty: true},
		{Key: "kind", Title: "Kind", About: "Event source: signed webhooks or Microsoft Graph.", Default: "signed"},
		{Key: "secret", Title: "Secret", About: "Secret used to sign events. Use ${NAME} to reference a variable.",
			Help: "INSECURE_NO_AUTH accepts unsigned events from this computer only.", Default: "", Secret: true, Empty: true},
		{Key: "unsigned", Title: "Unsigned", About: "Accept unsigned events from this computer only.", Default: false},
		{Key: "scheme", Title: "Signature", About: "How the service signs each event.", Default: "", Empty: true, Options: schemes},
		{Key: "events", Title: "Events", About: "Accepted event types, using the service's names.", Default: []string{}, Empty: true},
		{Key: "prompt", Title: "Prompt", About: "Prompt sent to the agent with event {fields} substituted.", Default: "", Empty: true},
		{Key: "skills", Title: "Skills", About: "Skills to load in each run.", Default: []string{}},
		{Key: "writable", Title: "Writable folders", About: "Additional folders runs can modify without approval.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "folder"}, Path: &config.Path{Kind: config.PathFolder},
			Split: config.SplitLines},
		{Key: "deliver", Title: "Deliver", About: "Comma-separated result destinations.",
			Help: "Empty delivers to icebath's notices. Use local to keep answers in the run history only.", Default: "", Empty: true},
		{Key: "deliver_only", Title: "Relay", About: "Deliver the prompt directly without running the agent.", Default: false},
		{Key: "mirror_to_session", Title: "Mirror to chat", About: "Also add each delivered message to the receiving chat's history.",
			Help: "A reply in that chat then continues from the delivered message.", Default: false},
		{Key: "cron_job", Title: "Job", About: "Scheduled job to trigger for each event.", Default: "", Empty: true},
		{Key: "script", Title: "Script", About: "Script from the scripts folder that filters or transforms events.", Default: "", Empty: true},
		{Key: "filters", Title: "Filters", About: "JSON filters each event must match.", Default: "", Empty: true},
		{Key: "coalesce_key", Title: "Group key", About: "Event field used to group related events into one run.", Default: "", Empty: true},
		{Key: "coalesce_window", Title: "Debounce interval", About: "Seconds to wait after the last event in a group before running.",
			Default: CoalesceWindow, Counts: "seconds", Least: config.Num(1)},
		{Key: "coalesce_max_wait", Title: "Maximum wait", About: "Maximum seconds to hold the first event in a group.", Default: CoalesceMaxWait,
			Counts: "seconds", Least: config.Num(1)},
		{Key: "toolsets", Title: "Toolsets", About: "Toolsets available when Restricted is enabled.", Default: []string{}},
		{Key: "restricted", Title: "Restricted", About: "Limit runs to the listed toolsets, or disable all tools if none are listed.", Default: false},
		{Key: "enabled", Title: "On", About: "Accept events for this route.", Default: true},
		{Key: "resources", Title: "Resources", About: "Microsoft Graph resources to subscribe to.", Default: []string{},
			Split: config.SplitLines},
		{Key: "changes", Title: "Changes", About: "Microsoft Graph change types to receive.", Default: []string{}, Empty: true},
		{Key: "resource_data", Title: "Content", About: "Include changed resource data in Microsoft Graph notifications.", Default: false},
	}
}

// schemes returns the signature verification options for a declared route.
func schemes() []config.Option {
	var out []config.Option
	for _, name := range hooksig.Names() {
		scheme, _ := hooksig.Named(name)
		out = append(out, config.Option{Value: scheme.Name, Title: scheme.Title, About: scheme.About})
	}
	return out
}
