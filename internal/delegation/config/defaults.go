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
	efforts := func() []config.Option {
		return provider.EffortOptions(config.Option{Title: "As the agent"})
	}
	return []config.Section{{
		Key:   Key,
		Title: "Subagents",
		About: "Helper agents that split up a big task",
		Group: config.GroupAbilities,
		Order: 70,
		Settings: []config.Setting{
			{Key: Provider, Title: "Provider", About: "The provider that subagents use instead of the agent's.", Default: "", Zero: "As the agent",
				Picks: providerconfig.PickProvider},
			{Key: Model, Title: "Model", About: "The model that subagents use instead of the agent's.", Default: "", Zero: "As the agent",
				Picks: providerconfig.PickModel},
			{Key: ReasoningEffort, Title: "Effort", About: "How much subagents think before they answer.", Default: "", Options: efforts,
				Picks: auxiliaryconfig.PickEffort},
			{Key: ServiceTier, Title: "Speed", About: "How fast the provider serves subagents, and at what price.",
				Help:    "Slow asks for the cheaper tier a provider keeps for work that can wait. A model without the tier runs at normal speed.",
				Default: "", Options: auxiliaryconfig.Speeds(config.Option{Title: "As the agent", About: "The speed of the chat that started them"},
					auxiliaryconfig.NormalSpeed)},
			{Key: Fallbacks, Title: "Fallbacks", About: "Models that subagents try in order when their own model fails.", Default: []string{},
				Zero: "As the agent", Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"}},
			{Key: MaxConcurrent, Title: "Concurrency", About: "How many subagents may run at the same time.",
				Help: "Each one uses model tokens, so more at once costs more.", Default: 10, Counts: "subagents", Least: config.Num(1)},
			{Key: MaxSpawnDepth, Title: "Depth", About: "How many levels deep subagents may start subagents of their own.",
				Help: "Each level multiplies the cost.", Default: 1, Counts: "levels", Least: config.Num(1)},
			{Key: OrchestratorEnabled, Title: "Orchestrate", About: "Let subagents start and lead subagents of their own.", Default: true},
			{Key: SubagentAutoApprove, Title: "Risky", About: "Let subagents run risky commands without asking.",
				Help: "When this is off, risky commands from subagents are refused.", Default: false},
			{Key: WorktreeIsolation, Title: "Worktrees", About: "Give each subagent a git worktree of its own, made from your current commit.",
				Default: false},
			{Key: Backend, Title: "Method", About: "Which method decides where each subagent runs.", Default: "default", Options: backends(values),
				Slash: "delegation", Picks: PickMethod, Advanced: true},
			{Key: Backends, Title: "Methods", About: "Settings of each method, listed by the name of the method.", Default: map[string]any{},
				Internal: true},
			{Key: BaseURL, Title: "Address", About: "The address of a server of your own for subagents.", Help: "Such as http://localhost:8080/v1.",
				Default: "", Zero: "The provider's address", Starts: []string{"http://", "https://"}, Advanced: true},
			{Key: APIKey, Title: "Key", About: "Your API key for the server at Address.", Default: "", Secret: true, Advanced: true},
			{Key: APIMode, Title: "Format", About: "Which API the server at Address speaks.", Default: "", Advanced: true,
				Options: config.Options(
					config.Option{Title: "Automatic", About: "Told from Address"},
					config.Option{Value: "chat_completions", Title: "OpenAI chat completions"},
					config.Option{Value: "codex_responses", Title: "OpenAI responses"},
					config.Option{Value: "anthropic_messages", Title: "Anthropic messages"},
				)},
			{Key: Command, Title: "Program", About: "A coding agent on this computer that answers for subagents.",
				Help: "A program that speaks the Agent Client Protocol, such as gemini. It answers in place of the provider and of the " +
					"server at Address.", Default: "", Zero: "None", Advanced: true},
			{Key: Args, Title: "Program arguments", About: "The arguments the program for subagents is started with.",
				Help: "Whatever has the program speak the protocol, such as --experimental-acp for the Gemini CLI.", Default: []string{},
				Entry: &config.Entry{Noun: "argument"}, Advanced: true},
			{Key: RequestOverrides, Title: "Fields", About: "Fields added as they are to every model request of a subagent.",
				Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "field", Name: "Name", Fields: []config.Setting{auxiliaryconfig.RequestField}}},
			{Key: MaxIterations, Title: "Steps", About: "The most model calls one subagent may make.", Default: 250, Counts: "calls",
				Least: config.Num(1), Advanced: true},
			{Key: OneshotMaxChildren, Title: "Oneshot", About: "The most subagents that a single-question run may start.", Default: 2,
				Zero: "No limit", Counts: "subagents", Least: config.Num(0), Advanced: true},
			{Key: ChildTimeout, Title: "Idle", About: "How long a subagent may go without progress before it is stopped.",
				Help: "A limit under 30 seconds is raised to 30 seconds.", Default: time.Duration(0), Zero: "No limit", Advanced: true},
			{Key: CompressionThreshold, Title: "Summarize", About: "The session size at which a subagent summarizes its older messages.", Default: 0,
				Zero: "The usual share", Counts: "tokens", Least: config.Num(16000), Advanced: true},
			{Key: MaxSummaryChars, Title: "Report", About: "The longest report that a subagent hands back whole.",
				Help: "A longer report is cut short and saved to a file.", Default: 24000, Zero: "No fixed limit", Counts: "characters",
				Least: config.Num(0), Advanced: true},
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
