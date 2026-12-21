package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Default character limits for MEMORY.md and USER.md.
const (
	DefaultMemoryLimit = 2200
	DefaultUserLimit   = 1375
)

// DefaultRecallTimeout is the default timeout for an external memory recall.
const DefaultRecallTimeout = 8 * time.Second

// Register registers the memory configuration section and dynamic external service options.
func Register(cfg *config.Config, services func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Memory",
		About: "Agent notes and facts about you",
		Group: config.GroupAbilities,
		Order: 55,
		Settings: []config.Setting{
			{Key: MemoryEnabled, Title: "Notes", About: "Let the agent keep notes on your setup and lessons learned.", Default: true, Slash: "memory",
				Apply: config.NewSessions},
			{Key: UserEnabled, Title: "About you", About: "Let the agent keep notes on who you are and how you work.", Default: true, Slash: "memory",
				Apply: config.NewSessions},
			{Key: Service, Title: "Service", About: "External memory service used alongside local notes.", Default: "", OptionsOf: services,
				Empty: true, Slash: "memory", Custom: true, Apply: config.NewSessions,
				Domain: &config.Domain{
					Domain:  "memory",
					Service: "icebath.memory.v1.MemoryService",
					RPCs:    []string{"State", "Setup"},
					Label:   "Memory",
				}},
			{Key: WriteApproval, Title: "Approval", About: "Ask before the agent changes notes.",
				Help: "Unattended changes wait for approval on the Memory screen.", Default: false},
			{Key: PendingExpiry, Title: "Approval expiry", About: "Time to approve a memory change before it expires.",
				Default: 30 * 24 * time.Hour, Unit: 24 * time.Hour, Empty: true, Advanced: true},
			{Key: NudgeInterval, Title: "Interval", About: "Messages between memory reviews.",
				Help:    "Leave blank to disable automatic reviews, such as when an external service saves memory automatically.",
				Default: 10, Counts: "turns", Empty: true, Least: config.Num(1), Advanced: true, Apply: config.NewSessions},
			{Key: Notices, Title: "Notices", About: "Detail level for memory update notifications.", Default: NoticesOn, Advanced: true,
				Options: config.Options(
					config.Option{Value: NoticesOn, Title: "On", About: "A short note about each change"},
					config.Option{Value: NoticesVerbose, Title: "Detailed", About: "A note with the text of each change"},
					config.Option{Value: NoticesOff, Title: "Off", About: "Save without notifying"},
				)},
			{Key: MemoryLimit, Title: "Notes size", About: "Maximum characters in agent notes.", Default: DefaultMemoryLimit,
				Counts: "characters", Least: config.Num(100), Advanced: true, Apply: config.NewSessions},
			{Key: UserLimit, Title: "About you size", About: "Maximum characters in notes about you.", Default: DefaultUserLimit,
				Counts: "characters", Least: config.Num(100), Advanced: true, Apply: config.NewSessions},
			{Key: RecallTimeout, Title: "Recall time limit", About: "Timeout for retrieving memory before a message.",
				Help:    "On timeout, send the message without memory. Temporarily skip services that repeatedly time out.",
				Default: DefaultRecallTimeout, Min: config.Bound(time.Second), Advanced: true, Apply: config.NextMessage},
			{Key: PrefetchSpill, Title: "Save long recalls", About: "Save long memory results to a file the agent can read.",
				Help: "Applies to external memory services only.", Default: false, Advanced: true, Apply: config.NextMessage},
		},
	}})
}
