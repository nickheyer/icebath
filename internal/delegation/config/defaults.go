package config

import (
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Methods that can run for the profile of the values, the choices of Method
type methods func(values *config.Config) func() []config.Option

// Registers the settings of subagents, the choice of method made for the profile whose settings are read, and the sections of the methods'
// own settings
func Register(cfg *config.Config, backends methods, own config.Registrant) {
	cfg.Register(sections(backends))
	cfg.Register(own)
}

// Section of the subagents, made for the profile of the values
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
				Help: "Leave empty to use the session's provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
			{Key: Model, Title: "Model", About: "Model override for subagents.",
				Help: "Leave empty to use the session model, or the default model for the provider above.", Default: "", Empty: true,
				Picks: providerconfig.PickModel},
			{Key: ReasoningEffort, Title: "Effort", About: "How much subagents think before they answer.",
				Help: "Empty takes the session's effort.", Default: "", Empty: true, Options: provider.EffortChoices,
				Picks: auxiliaryconfig.PickEffort},
			{Key: ServiceTier, Title: "Speed", About: "How fast the provider serves subagents, and at what price.",
				Help: "Slow uses a cheaper processing tier when supported, and normal speed otherwise. Leave empty to inherit the session's speed.", Default: "", Empty: true,
				Options: provider.SpeedOptions(provider.NormalSpeed)},
			{Key: FallbackSource, Title: "Fallbacks", About: "Which models subagents try in order when their own model fails.",
				Default: FallbacksSession, Options: config.Options(
					config.Option{Value: FallbacksSession, Title: "Session",
						About: "Inherit session fallbacks unless the subagent has its own model"},
					config.Option{Value: FallbacksThese, Title: "Listed", About: "The models listed under Fallback models"},
					config.Option{Value: FallbacksNone, Title: "None", About: "No fallback model"},
				)},
			{Key: Fallbacks, Title: "Fallback models", About: "Models that subagents try in order when their own model fails.", Default: []string{},
				Empty: true, Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"},
				ShownWhen: &config.When{Key: FallbackSource, Is: []string{FallbacksThese}}},
			{Key: MaxConcurrent, Title: "Concurrency", About: "How many subagents may run at the same time.",
				Help: "Each one uses model tokens, so more at once costs more.", Default: Concurrency, Counts: "subagents", Least: config.Num(1)},
			{Key: MaxSpawnDepth, Title: "Depth", About: "Maximum subagent nesting depth.",
				Help: "Each level multiplies the cost.", Default: 1, Counts: "levels", Least: config.Num(1)},
			{Key: SubagentAutoApprove, Title: "Risky", About: "Let subagents run risky commands without asking.",
				Help: "When this is off, risky commands from subagents are refused.", Default: false},
			{Key: WorktreeIsolation, Title: "Worktrees", About: "Give each subagent its own git worktree, created from your current commit.",
				Default: false},
			{Key: AutoResume, Title: "Auto resume",
				About:   "Continue stopped subagents on their own once their limit lifts or icebath restarts.",
				Help:    "It spends tokens without you. Each subagent gets two tries, and gives up with one failure after the deadline.",
				Default: false},
			{Key: Backend, Title: "Method", About: "Which method decides where each subagent runs.", Default: "default", Options: backends(values),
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
				About: "How long other subagents of a call wait for the first one to warm the prompt cache.",
				Help: "Zero starts them all at once. They start as soon as the first one's reply begins, so the wait is one reply's first token " +
					"at most.", Default: time.Duration(0), Unit: time.Second, Empty: true, Min: config.Bound(0), Max: config.Bound(MaxPrefixStagger),
				Advanced: true},
			{Key: ChildTimeout, Title: "Idle", About: "How long a subagent may go without progress before it is stopped.",
				Help: "Leave empty for no limit. A subagent that stops answering is still stopped.", Default: time.Duration(0),
				Empty: true, Unlimited: true, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: ResumableTTL, Title: "Resume window", About: "How long a stopped subagent can be continued and keeps the worktree.",
				Help: "Zero lets no stopped subagent be continued.", Default: ResumeWindow, Unit: time.Hour, Empty: true, Min: config.Bound(0),
				Advanced: true},
			{Key: MaxResumable, Title: "Kept for resume", About: "How many stopped subagents keep the worktree for a later continue.",
				Help: "The oldest past this number lose the hold on the worktree and can still be continued.", Default: KeptResumable,
				Counts: "subagents", Least: config.Num(0), Advanced: true},
			{Key: AutoResumeDeadline, Title: "Resume deadline",
				About: "How long after the first stop a subagent may still be resumed automatically.",
				Help:  "Past it, the subagent gives up with one failure and can still be continued by hand.", Default: DefaultResumeDeadline,
				Unit: time.Minute, Empty: true, Min: config.Bound(0), Advanced: true,
				ShownWhen: &config.When{Key: AutoResume, Is: []string{"true"}}},
			{Key: CompressionThreshold, Title: "Summarize", About: "The session size at which a subagent summarizes its older messages.",
				Help: "Empty takes the usual share of the model's window.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(16000),
				Advanced: true},
			{Key: MaxSummaryChars, Title: "Report", About: "Maximum subagent report length.",
				Help: "Longer reports are shortened and saved to a file.", Default: 24000, Empty: true, Counts: "characters",
				Least: config.Num(1), Advanced: true},
			{Key: GatewayMode, Title: "Chats", About: "Whether subagents in chat apps finish within the reply or in the background.",
				Default: GatewayAuto, Advanced: true, Options: config.Options(
					config.Option{Value: GatewayAuto, Title: "Automatic", About: "Decided by the chat app"},
					config.Option{Value: GatewayInline, Title: "Inline", About: "Wait for subagents before the reply ends"},
					config.Option{Value: GatewayBackground, Title: "Background", About: "Report each subagent when it finishes"},
				)},
			{Key: IndependentCompletions, Title: "Individual", About: "Report each background subagent separately.",
				Default: false, Advanced: true},
			{Key: InheritMCPToolsets, Title: "MCP", About: "Include MCP tools for subagents with restricted toolsets.",
				Default: true, Advanced: true},
			{Key: SurfaceChildProcessNotifications, Title: "Updates", About: "Show updates from background processes that subagents start.",
				Default: false, Advanced: true},
		},
	}}
}

// SubagentFallbacks returns the fallback models subagents try, and nil to keep the session's fallbacks.
func SubagentFallbacks(cfg *config.Config) []string {
	switch cfg.GetString(FallbackSource) {
	case FallbacksThese:
		return append([]string{}, cfg.GetStringSlice(Fallbacks)...)
	case FallbacksNone:
		return []string{}
	}
	return nil
}
