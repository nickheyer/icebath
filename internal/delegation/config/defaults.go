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

func (backends sections) Sections(values *config.Config) []config.Section {
	return []config.Section{{
		Key:   Key,
		Title: "Subagents",
		About: "Helper agents that split up a big task",
		Group: config.GroupAbilities,
		Order: 70,
		Settings: []config.Setting{
			{Key: Provider, Title: "Provider", About: "The provider that subagents use instead of their session's.",
				Help: "Empty takes the session's provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
			{Key: Model, Title: "Model", About: "The model that subagents use instead of their session's.",
				Help: "Empty takes the session's model, or the default model of a provider named above.", Default: "", Empty: true,
				Picks: providerconfig.PickModel},
			{Key: ReasoningEffort, Title: "Effort", About: "How much subagents think before they answer.",
				Help: "Empty takes the session's effort.", Default: "", Empty: true, Options: provider.EffortChoices,
				Picks: auxiliaryconfig.PickEffort},
			{Key: ServiceTier, Title: "Speed", About: "How fast the provider serves subagents, and at what price.",
				Help: "Slow asks for the cheaper tier a provider keeps for work that can wait. A model without the tier runs at normal speed. " +
					"Empty takes the speed of the session that started them.", Default: "", Empty: true,
				Options: provider.SpeedOptions(provider.NormalSpeed)},
			{Key: FallbackSource, Title: "Fallbacks", About: "Which models subagents try in order when their own model fails.",
				Default: FallbacksSession, Options: config.Options(
					config.Option{Value: FallbacksSession, Title: "The session's",
						About: "Those of the session that started them, none for a subagent on a model of its own"},
					config.Option{Value: FallbacksThese, Title: "These", About: "The models listed under Fallback models"},
					config.Option{Value: FallbacksNone, Title: "None", About: "No fallback model"},
				)},
			{Key: Fallbacks, Title: "Fallback models", About: "Models that subagents try in order when their own model fails.", Default: []string{},
				Empty: true, Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"},
				ShownWhen: &config.When{Key: FallbackSource, Is: []string{FallbacksThese}}},
			{Key: MaxConcurrent, Title: "Concurrency", About: "How many subagents may run at the same time.",
				Help: "Each one uses model tokens, so more at once costs more.", Default: Concurrency, Counts: "subagents", Least: config.Num(1)},
			{Key: MaxSpawnDepth, Title: "Depth", About: "How many levels deep subagents may start subagents of their own.",
				Help: "Each level multiplies the cost.", Default: 1, Counts: "levels", Least: config.Num(1)},
			{Key: SubagentAutoApprove, Title: "Risky", About: "Let subagents run risky commands without asking.",
				Help: "When this is off, risky commands from subagents are refused.", Default: false},
			{Key: WorktreeIsolation, Title: "Worktrees", About: "Give each subagent a git worktree of its own, made from your current commit.",
				Default: false},
			{Key: Backend, Title: "Method", About: "Which method decides where each subagent runs.", Default: "default", Options: backends(values),
				Slash: "delegation", Picks: PickMethod, Advanced: true},
			{Key: Backends, Title: "Methods", About: "Settings of each method, listed by the name of the method.", Default: map[string]any{},
				Internal: true},
			{Key: RequestOverrides, Title: "Fields", About: "Fields added as they are to every model request of a subagent.",
				Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "field", Name: "Name", Fields: []config.Setting{auxiliaryconfig.RequestField}}},
			{Key: MaxIterations, Title: "Steps", About: "The most model calls one subagent may make.", Default: Steps, Counts: "calls",
				Least: config.Num(1), Advanced: true},
			{Key: OneshotMaxChildren, Title: "Oneshot", About: "The most subagents that a single-question run may start.", Default: 2,
				Empty: true, Counts: "subagents", Least: config.Num(1), Advanced: true},
			{Key: ChildTimeout, Title: "Idle", About: "How long a subagent may go without progress before it is stopped.", Default: IdleLimit,
				Empty: true, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: CompressionThreshold, Title: "Summarize", About: "The session size at which a subagent summarizes its older messages.",
				Help: "Empty takes the usual share of the model's window.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(16000),
				Advanced: true},
			{Key: MaxSummaryChars, Title: "Report", About: "The longest report that a subagent hands back whole.",
				Help: "A longer report is cut short and saved to a file.", Default: 24000, Empty: true, Counts: "characters",
				Least: config.Num(1), Advanced: true},
			{Key: GatewayMode, Title: "Chats", About: "Whether subagents in chat apps finish within the reply or in the background.",
				Default: GatewayAuto, Advanced: true, Options: config.Options(
					config.Option{Value: GatewayAuto, Title: "Automatic", About: "Decided by the chat app"},
					config.Option{Value: GatewayInline, Title: "Inline", About: "Wait for subagents before the reply ends"},
					config.Option{Value: GatewayBackground, Title: "Background", About: "Report each subagent when it finishes"},
				)},
			{Key: IndependentCompletions, Title: "Individual", About: "Report each background subagent on its own, not as a group.",
				Default: false, Advanced: true},
			{Key: InheritMCPToolsets, Title: "MCP", About: "Give the MCP tools of the agent to subagents that are limited to some tools.",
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
