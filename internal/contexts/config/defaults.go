package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Registers the settings of long sessions, engines the engines the profile of the settings may run
func Register(cfg *config.Config, engines func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Long sessions",
		About: "Context window summaries and trimming",
		Group: config.GroupSessions,
		Order: 20,
		Settings: []config.Setting{
			{Key: Engine, Title: "Method", About: "Method for keeping sessions within the context limit.", Default: Compressor,
				OptionsOf: engines, Apply: config.NewSessions, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CompressionKey,
		Parent: Key,
		Title:  "Summaries",
		About:  "When older messages are summarized and what is kept",
		Order:  10,
		Into:   Key,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Shorten long sessions", About: "Summarize older messages when a session nears the model's context limit.", Default: true,
				Env: []string{"CONTEXT_COMPRESSION_ENABLED"}},
			{Key: Threshold, Title: "Start at", About: "How full the context window gets before older messages are summarized.",
				Default: StartShare, Counts: config.Share, Least: config.Num(0.01), Most: config.Num(1),
				Env: []string{"CONTEXT_COMPRESSION_THRESHOLD"}},
			{Key: IdleCompact, Title: "After idle time", About: "How long a session sits idle before it is summarized.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(0)},
			{Key: ModelThresholds, Title: "Start per model", About: "Summarization thresholds for specific models.",
				Default: map[string]any{}, Advanced: true, Picks: providerconfig.PickModel,
				Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{
					{Title: "Start at", About: "How full the context window gets before older messages are summarized.", Default: StartShare,
						Counts: config.Share, Least: config.Num(0.01), Most: config.Num(1)}}}},
			{Key: ProviderStart, Title: "Provider start", About: "Use a provider's summarization threshold for its models instead of the Start at setting.",
				Help: "A model listed under Start per model keeps its own threshold.", Default: true, Advanced: true},
			{Key: ProviderStartNotice, Title: "Provider start notice", About: "Notify when a provider's threshold replaces the Start at setting.",
				Help: "Each model gets one notice for each change of the threshold.", Default: true, Advanced: true},
			{Key: ThresholdTokens, Title: "Token cap", About: "Token count that triggers summarization regardless of context percentage.",
				Default: 0, Empty: true, Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: TargetRatio, Title: "Target size", About: "Target summary size as a fraction of the original context.", Default: 0.2,
				Counts: config.Share, Least: config.Num(0.1), Most: config.Num(0.8), Clamp: true, Advanced: true},
			{Key: ProtectFirstN, Title: "First messages kept", About: "Opening messages to preserve.", Default: 3, Counts: "messages",
				Least: config.Num(0), Advanced: true},
			{Key: ProtectLastN, Title: "Last messages kept", About: "Recent messages to preserve.", Default: 20,
				Counts: "messages", Least: config.Num(0), Advanced: true},
			{Key: MinTailUsers, Title: "User messages kept", About: "Recent user messages to preserve verbatim.", Default: 1,
				Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: TailMode, Title: "Recent history", About: "How recent messages are kept when a session is summarized.", Default: TailLean,
				Advanced: true, Options: config.Options(
					config.Option{Value: TailLean, Title: "Lean", About: "Keep a shortened recent history"},
					config.Option{Value: TailLegacy, Title: "Fixed", About: "Keep a fixed amount of recent history"},
				)},
			{Key: InPlace, Title: "Same session", About: "Keep the current session after summarizing older messages.",
				Default: true, Advanced: true},
			{Key: PrepareAhead, Title: "Prepare ahead", About: "Prepare a summary before reaching the context threshold.",
				Default: false, Advanced: true},
			{Key: MaxAttempts, Title: "Attempts per reply", About: "Maximum summarization attempts per reply.", Default: 3,
				Counts: "attempts", Least: config.Num(1), Most: config.Num(10), Clamp: true, Advanced: true},
			{Key: AbortOnFailure, Title: "Keep on failure", About: "Preserve all messages if summarization fails.",
				Default: false, Advanced: true},
			{Key: CheckpointRequired, Title: "Require a checkpoint", About: "Wait to summarize until a memory service has saved a session checkpoint.",
				Help:    "Requires a memory service with checkpoint support. Providers that manage sessions remotely are blocked.",
				Default: false, Advanced: true},
			{Key: ProgressNotices, Title: "Step notices", About: "Show a status message for each step while a session is summarized.", Default: false,
				Advanced: true},
			{Key: IdleTimeout, Title: "Stall limit", About: "Stop summarization after this much inactivity.",
				Help: "Extends to match the summary model's timeout.", Default: 2 * time.Minute, Empty: true, Advanced: true},
			{Key: TotalCeiling, Title: "Time limit", About: "Maximum summarization duration.", Default: 10 * time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: PruneTokens, Title: "Early trim point", About: "The session size at which old tool output is trimmed early.", Default: 0,
				Empty: true, Counts: "tokens", Least: config.Num(1), Advanced: true},
			{Key: PruneMinChars, Title: "Smallest trimmed output", About: "Minimum size for a tool output to be trimmed early.", Default: 8000,
				Counts: "characters", Least: config.Num(200), Clamp: true, Advanced: true},
			{Key: PruneMinReclaim, Title: "Least trim gain", About: "Minimum tokens an early trim must free.", Default: 4096,
				Counts: "tokens", Least: config.Num(0), Clamp: true, Advanced: true},
			{Key: MicroCompact, Title: "Running summary", About: "Fold the oldest exchange into a running summary after each reply.", Default: false,
				Advanced: true},
			{Key: MicroEveryNTurns, Title: "Running summary pace", About: "Replies between running summary updates.", Default: 1,
				Counts: "replies", Least: config.Num(1), Advanced: true},
			{Key: MicroDefragTokens, Title: "Running summary repack", About: "Running summary size that triggers recompression.",
				Default: 2000, Counts: "tokens", Least: config.Num(1), Clamp: true, Advanced: true},
			{Key: CodexNative, Title: "Codex compaction", About: "Use Codex compaction through the Responses API.", Default: false,
				Advanced: true},
			{Key: CodexCompactThreshold, Title: "Compaction threshold", About: "Context size that triggers Codex compaction.", Default: 0,
				Empty: true, Counts: "tokens", Least: config.Num(1), Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    TrimKey,
		Parent: Key,
		Title:  "Memory use",
		About:  "Release unused session memory",
		Order:  20,
		Into:   Key,
		Settings: []config.Setting{
			{Key: TrimEnabled, Title: "Release memory", About: "Release unused memory when sessions close.",
				Help: "Also runs after summaries, large tool results and each idle minute.", Default: true,
				Advanced: true},
			{Key: TrimCooldown, Title: "Least wait", About: "Minimum time between memory releases.",
				Help:    "Waits at least five seconds after a session closes to combine releases.",
				Default: time.Minute, Min: config.Bound(0), Max: config.Bound(time.Hour), Advanced: true},
			{Key: TrimLogLeast, Title: "Logged from", About: "Minimum memory change in megabytes to log.",
				Default: 0.0, Counts: "MB", Least: config.Num(0), Advanced: true},
			{Key: TrimLogEvery, Title: "Logged once in", About: "Memory releases per log entry.",
				Help: "Releases triggered by closing sessions are always logged.", Default: 1, Counts: "times", Least: config.Num(1),
				Advanced: true},
		},
	}})
}
