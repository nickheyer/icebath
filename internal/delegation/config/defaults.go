package config

import (
	"time"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// methods builds options for the delegation method picker.
type methods func(values *config.Config) func() []config.Option

// Register adds subagent settings and method-specific sections to cfg.
func Register(cfg *config.Config, backends methods, own config.Registrant) {
	cfg.Register(sections(backends))
	cfg.Register(own)
}

// sections builds the Subagents configuration section.
type sections methods

func (sections) Prefixes() []string {
	return []string{Key}
}

func (backends sections) Sections(values *config.Config) []config.Section {
	return []config.Section{{
		Key:   Key,
		Title: "Subagents",
		About: "Models and limits for delegated tasks",
		Group: config.GroupAbilities,
		Order: 70,
		Settings: []config.Setting{
			{Key: Provider, Title: "Provider", About: "Provider override for subagents.",
				Help: "Leave blank to use the session provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
			{Key: Model, Title: "Model", About: "Model override for subagents.",
				Help: "Leave blank to use the session model or the default model for the provider above.", Default: "", Empty: true,
				Picks: providerconfig.PickModel},
			{Key: ReasoningEffort, Title: "Effort", About: "How much subagents think before answering.",
				Help: "Leave blank to use the session effort.", Default: "", Empty: true, Options: provider.EffortChoices,
				Picks: auxiliaryconfig.PickEffort},
			{Key: ServiceTier, Title: "Speed", About: "Processing speed and cost tier for subagents.",
				Help: "Slow uses a cheaper processing tier when supported, and normal speed otherwise. Leave blank to inherit the session speed.", Default: "", Empty: true,
				Options: provider.SpeedOptions(provider.NormalSpeed)},
			{Key: FallbackSource, Title: "Fallbacks", About: "Which models subagents try when their primary model fails.",
				Default: FallbacksSession, Options: config.Options(
					config.Option{Value: FallbacksSession, Title: "Session",
						About: "Inherit session fallbacks unless the subagent sets a model"},
					config.Option{Value: FallbacksThese, Title: "Listed", About: "Use the models listed under Fallback models"},
					config.Option{Value: FallbacksNone, Title: "None", About: "Disable fallback models"},
				)},
			{Key: Fallbacks, Title: "Fallback models", About: "Models that subagents try in order when their primary model fails.", Default: []string{},
				Empty: true, Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"},
				ShownWhen: &config.When{Key: FallbackSource, Is: []string{FallbacksThese}}},
			{Key: MaxConcurrent, Title: "Concurrency", About: "Maximum number of subagents running at once.",
				Help: "Each subagent uses model tokens, so higher concurrency increases cost.", Default: Concurrency, Counts: "subagents", Least: config.Num(1)},
			{Key: MaxSpawnDepth, Title: "Depth", About: "Maximum subagent nesting depth.",
				Help: "Each nesting level multiplies cost.", Default: 1, Counts: "levels", Least: config.Num(1)},
			{Key: SubagentAutoApprove, Title: "Risky", About: "Let subagents run risky commands without asking.",
				Help: "When off, risky commands from subagents are refused.", Default: false},
			{Key: WorktreeIsolation, Title: "Worktrees", About: "Give each subagent a separate git worktree from your current commit.",
				Default: false},
			{Key: AutoResume, Title: "Auto resume",
				About:   "Automatically resume stopped subagents when limits lift or icebath restarts.",
				Help:    "Spends tokens automatically. Each subagent gets two retries and fails after the deadline.",
				Default: false},
			{Key: Backend, Title: "Method", About: "Execution method that decides where each subagent runs.", Default: "default", Options: backends(values),
				Slash: "delegation", Picks: PickMethod, Apply: config.NewSessions, Advanced: true},
			{Key: Backends, Title: "Methods", About: "Settings grouped by delegation method.", Default: map[string]any{},
				Internal: true},
			{Key: RequestOverrides, Title: "Fields", About: "Extra fields added to each subagent model request.",
				Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "field", Name: "Name", Fields: []config.Setting{auxiliaryconfig.RequestField}}},
			{Key: MaxIterations, Title: "Steps", About: "Maximum model calls per subagent.", Default: 0, Empty: true, Unlimited: true,
				Counts: "calls", Advanced: true},
			{Key: OneshotMaxChildren, Title: "Oneshot", About: "Maximum subagents per single-question run.", Default: 2,
				Empty: true, Counts: "subagents", Least: config.Num(1), Advanced: true},
			{Key: PrefixStagger, Title: "Cache warm-up",
				About: "Maximum wait for sibling subagents while the first warms the prompt cache.",
				Help: "Zero starts all subagents at once. Siblings start as soon as the first reply begins, waiting at most one first-token " +
					"latency.", Default: time.Duration(0), Unit: time.Second, Empty: true, Min: config.Bound(0), Max: config.Bound(MaxPrefixStagger),
				Advanced: true},
			{Key: ChildTimeout, Title: "Idle", About: "Idle timeout before an inactive subagent is stopped.",
				Help: "Leave blank for no timeout. Unresponsive subagents are still stopped.", Default: time.Duration(0),
				Empty: true, Unlimited: true, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: ResumableTTL, Title: "Resume window", About: "How long a stopped subagent can resume and retain a worktree.",
				Help: "Zero prevents stopped subagents from resuming.", Default: ResumeWindow, Unit: time.Hour, Empty: true, Min: config.Bound(0),
				Advanced: true},
			{Key: MaxResumable, Title: "Kept for resume", About: "Maximum stopped subagents that retain a worktree for resuming.",
				Help: "Older subagents beyond this limit release their worktree but can still resume.", Default: KeptResumable,
				Counts: "subagents", Least: config.Num(0), Advanced: true},
			{Key: AutoResumeDeadline, Title: "Resume deadline",
				About: "How long after the first stop a subagent can resume automatically.",
				Help:  "After the deadline, the subagent fails and must be resumed manually.", Default: DefaultResumeDeadline,
				Unit: time.Minute, Empty: true, Min: config.Bound(0), Advanced: true,
				ShownWhen: &config.When{Key: AutoResume, Is: []string{"true"}}},
			{Key: CompressionThreshold, Title: "Summarize", About: "Session size at which a subagent summarizes older messages.",
				Help: "Leave blank to use the default share of the model context window.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(16000),
				Advanced: true},
			{Key: MaxSummaryChars, Title: "Report", About: "Maximum subagent report length.",
				Help: "Longer reports are truncated and saved to a file.", Default: 24000, Empty: true, Counts: "characters",
				Least: config.Num(1), Advanced: true},
			{Key: GatewayMode, Title: "Chats", About: "Whether subagents in chat apps finish inline or in the background.",
				Default: GatewayAuto, Advanced: true, Options: config.Options(
					config.Option{Value: GatewayAuto, Title: "Automatic", About: "Decided by the chat app"},
					config.Option{Value: GatewayInline, Title: "Inline", About: "Wait for subagents before ending the reply"},
					config.Option{Value: GatewayBackground, Title: "Background", About: "Report each subagent when it finishes"},
				)},
			{Key: IndependentCompletions, Title: "Individual", About: "Report each background subagent separately.",
				Default: false, Advanced: true},
			{Key: InheritMCPToolsets, Title: "MCP", About: "Include MCP tools for subagents with restricted toolsets.",
				Default: true, Advanced: true},
			{Key: SurfaceChildProcessNotifications, Title: "Updates", About: "Show updates from background processes started by subagents.",
				Default: false, Advanced: true},
		},
	}}
}

// SubagentFallbacks returns the configured fallback models, or nil to inherit the session's fallbacks.
func SubagentFallbacks(cfg *config.Config) []string {
	switch cfg.GetString(FallbackSource) {
	case FallbacksThese:
		return append([]string{}, cfg.GetStringSlice(Fallbacks)...)
	case FallbacksNone:
		return []string{}
	}
	return nil
}
