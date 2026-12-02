package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Built-in limits of the two files, in characters
const (
	DefaultMemoryLimit = 2200
	DefaultUserLimit   = 1375
)

// Longest the outside service recalls for a message when nothing says, alpha's bound on one external prefetch
const DefaultRecallTimeout = 8 * time.Second

// Registers the settings of memory, services the outside services the profile of the settings may pick
func Register(cfg *config.Config, services func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Memory",
		About: "What the agent remembers between sessions",
		Group: config.GroupAbilities,
		Order: 55,
		Settings: []config.Setting{
			{Key: MemoryEnabled, Title: "Notes", About: "Let the agent keep notes on your setup and its lessons.", Default: true, Slash: "memory",
				Apply: config.NewSessions},
			{Key: UserEnabled, Title: "About you", About: "Let the agent keep notes on who you are and how you work.", Default: true, Slash: "memory",
				Apply: config.NewSessions},
			{Key: Service, Title: "Service", About: "An outside memory service the agent uses beside its notes.", Default: "", OptionsOf: services,
				Zero: "None", Slash: "memory", Custom: true, Apply: config.NewSessions},
			{Key: WriteApproval, Title: "Approval", About: "Ask before the agent changes its notes.",
				Help: "Where nobody can be asked, the change waits for you on the Memory screen.", Default: false},
			{Key: PendingExpiry, Title: "Waiting changes", About: "How long a change held for your approval waits before it is dropped.",
				Default: 30 * 24 * time.Hour, Unit: 24 * time.Hour, Zero: "Forever", Advanced: true},
			{Key: NudgeInterval, Title: "Interval", About: "Turns between reviews of the conversation for what to remember.",
				Default: 10, Counts: "turns", Zero: "Never", Least: config.Num(0), Advanced: true, Apply: config.NewSessions},
			{Key: Notices, Title: "Notices", About: "How much you are told when a review saves something.", Default: NoticesOn, Advanced: true,
				Options: config.Options(
					config.Option{Value: NoticesOn, Title: "On", About: "A short note of what changed"},
					config.Option{Value: NoticesVerbose, Title: "Detailed", About: "A note with the text of each change"},
					config.Option{Value: NoticesOff, Title: "Off", About: "Save without a word"},
				)},
			{Key: MemoryLimit, Title: "Notes size", About: "Most characters the agent's notes may hold.", Default: DefaultMemoryLimit,
				Counts: "characters", Least: config.Num(100), Advanced: true, Apply: config.NewSessions},
			{Key: UserLimit, Title: "About you size", About: "Most characters the notes about you may hold.", Default: DefaultUserLimit,
				Counts: "characters", Least: config.Num(100), Advanced: true, Apply: config.NewSessions},
			{Key: RecallTimeout, Title: "Recall time limit", About: "Longest the memory service may take to recall for a message.",
				Help:    "Past it the message goes without, and a service that keeps being late is skipped for a while.",
				Default: DefaultRecallTimeout, Min: config.Bound(time.Second), Advanced: true, Apply: config.NextMessage},
			{Key: PrefetchSpill, Title: "Spill long recalls", About: "Save a long recall to a file the agent can read, not in the message.",
				Help: "Applies to outside memory services only.", Default: false, Advanced: true, Apply: config.NextMessage},
		},
	}})
}
