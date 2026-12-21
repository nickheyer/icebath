package config

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// choices builds profile-scoped setting options for the active config.
type choices func(values *config.Config) func() []config.Option

// instances returns configured providers in profile file order.
type instances func(values *config.Config) []provider.Kept

// Register adds profile-scoped agent sections (model, mixtures, prompt, tool loops) and global display, notification, and CLI sections.
func Register(cfg *config.Config, providers, personalities choices, own instances, chats choices) {
	cfg.Register(sections{providers: providers, personalities: personalities, instances: own, chats: chats})
	cfg.Register(config.Sections{shown(), working(), printed()})
}

// sections provides profile-scoped subsections under the agent key.
type sections struct {
	providers, personalities choices
	instances                instances
	// Profile chat apps, or nil if none exist.
	chats choices
}

func (sections) Prefixes() []string {
	return []string{Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	return []config.Section{s.agent(values), s.mixtures(values), prompt(s.personalities(values), s.apps(values)), loops()}
}

// apps returns built-in icebath clients followed by the profile's chat apps.
func (s sections) apps(values *config.Config) func() []config.Option {
	var chats func() []config.Option
	if s.chats != nil {
		chats = s.chats(values)
	}
	return func() []config.Option {
		out := Apps()
		if chats == nil {
			return out
		}
		for _, app := range chats() {
			if !slices.ContainsFunc(out, func(known config.Option) bool { return known.Value == app.Value }) {
				out = append(out, app)
			}
		}
		return out
	}
}

func (s sections) agent(values *config.Config) config.Section {
	providers := s.providers(values)
	return config.Section{
		Key:   Key,
		Title: "Agent",
		About: "Default model, reasoning and fallbacks",
		Group: config.GroupModels,
		Order: 20,
		Settings: []config.Setting{
			{Key: Provider, Title: "Provider", About: "Default provider for new sessions.",
				Help: "Leave empty to use the first provider with available credentials.", Default: "", Empty: true,
				Picks: providerconfig.PickProvider, Custom: true, Apply: config.NewSessions, Options: providers,
				Domain: &config.Domain{
					Domain:  "model",
					Service: "icebath.provider.v1.ProviderService",
					RPCs:    []string{"List", "Specs", "Models", "Guard", "Allow", "SetPrimary"},
					Label:   "Model",
				}},
			{Key: Model, Title: "Model", About: "Default model for new sessions.", Help: "Leave empty to use the provider's default model.",
				Default: "", Empty: true, Picks: providerconfig.PickModel, Custom: true, Apply: config.NewSessions,
				Domain: &config.Domain{
					Domain:  "model",
					Service: "icebath.provider.v1.ProviderService",
					RPCs:    []string{"List", "Models", "Guard", "Allow", "SetPrimary"},
					Label:   "Model",
				}},
			{Key: ChatModel, Title: "Chat model", About: "Model selected by the chat app's rules.", Default: "",
				Internal: true},
			{Key: ModelOnce, Title: "Next-reply model", About: "Use for the next reply, then return to the session model.",
				Default: "", Internal: true},
			{Key: SaveSwitches, Title: "Save model switches", About: "Use the selected model for new sessions too.",
				Help: "Choose whether a model applies to this session, new sessions too, or just the next reply. A profile without a model always saves the first choice.", Default: false, Advanced: true},
			{Key: ReasoningEffort, Title: "Reasoning effort", About: "How much the model thinks before it answers.",
				Help: "Leave empty to use the model's default.", Default: "", Empty: true, Picks: auxiliaryconfig.PickEffort, Apply: config.NewSessions,
				Options: provider.EffortChoices},
			{Key: ReasoningOverrides, Title: "Reasoning by model", About: "Model-specific reasoning effort overrides.",
				Help: "/reasoning high --model sets it for the model in use.", Default: map[string]any{}, Empty: true, Apply: config.NextMessage,
				Advanced: true, Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{{Key: "", Title: "Reasoning effort",
					About: "How much the model thinks before it answers.", Default: "", Need: true, Options: provider.LadderOptions}}}},
			{Key: Fallbacks, Title: "Fallback models", About: "Models to try in order when the main model fails.", Default: []string{}, Empty: true,
				Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"}, Apply: config.NewSessions},
			{Key: ServiceTier, Title: "Speed", About: "Request faster replies at a higher price, when supported.",
				Help: "Uses OpenAI Priority Processing or Anthropic fast mode. Automatic enables it for the Fast window after each message. Change it with /fast.", Default: provider.SpeedNormal, Options: provider.SpeedChoices, Apply: config.NewSessions, Advanced: true},
			{Key: FastWindow, Title: "Fast window", About: "Duration of fast mode after each message when speed is Automatic.",
				Help:    "First reply only limits fast mode to the session's first reply. Steering or answering the agent resets the window.",
				Default: provider.FastLength, Empty: true, Min: config.Bound(time.Second), Apply: config.NextMessage, Advanced: true},
			{Key: BusyInputMode, Title: "Enter while busy", About: "How to handle messages sent during a reply.", Default: BusyInterrupt,
				Apply: config.NewSessions, Options: BusyChoices},
			{Key: BusyChatMode, Title: "Chat while busy", About: "How to handle chat app messages sent during a reply.",
				Default: "", Empty: true, Follows: BusyInputMode, Options: BusyChoices, Advanced: true},
			{Key: OrphanEndGrace, Title: "Orphaned session delay", About: "Time before a disconnected session ends automatically.",
				Help: "Stops orphaned sessions after an abrupt client exit.", Default: 5 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: Thinking, Title: "Reasoning display", About: "How to display model reasoning.", Default: ThinkingFolded,
				Scope: config.ScopeClient, Options: config.Options(
					config.Option{Value: ThinkingHidden, Title: "Hidden"},
					config.Option{Value: ThinkingFolded, Title: "Collapsed", About: "Collapsed with a summary and expandable on demand"},
					config.Option{Value: ThinkingOpen, Title: "Expanded"},
				)},
			{Key: ShowCommentary, Title: "Show commentary", About: "Show the notes a model writes between steps in the transcript.",
				Help: "When off, those notes stay part of the model's reasoning.", Default: true},
			{Key: QuietWarnings, Title: "Hide background warnings", About: "Hide background warnings from the session view while the agent still reads them.",
				Help: "The reply the agent gives to such a warning is hidden with it.", Default: false, Apply: config.NextMessage},
			{Key: Splash, Title: "Splash", About: "Show the backdrop when a new session opens.", Default: false,
				Clients: []string{config.ClientTUI}},
			{Key: TurnSummary, Title: "Reply summary", About: "Show a summary of actions and elapsed time after each reply.",
				Help:    "Includes edits, commands, reads, searches, elapsed time, tokens and cost. Appears when a reply uses tools or takes at least 2 seconds.",
				Default: true, Advanced: true, Scope: config.ScopeClient},
			{Key: FailedEdits, Title: "Report failed edits", About: "List failed file edits below the final answer.",
				Help: "Visible to you and in chat apps. Excludes files later edited successfully or changed since the failure. Not sent to the model.", Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: ExplainEndings, Title: "Explain incomplete replies", About: "Explain why a reply ended without an answer and how to continue.",
				Help:    "Visible to you and in chat apps, but not sent to the model.",
				Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: MaxTurns, Title: "Max steps", About: "Maximum model calls per reply.", Default: 0, Empty: true, Unlimited: true,
				Counts: "calls", Apply: config.NextMessage},
			{Key: GoalsMaxTurns, Title: "Goal replies", About: "Replies a goal can use before the agent pauses.",
				Help: "Use /goal resume to reset the reply budget.", Default: 20, Counts: "replies", Least: config.Num(1),
				Apply: config.NextMessage, Advanced: true},
			{Key: Aliases, Title: "Model shortcuts", About: "Short names you can use in place of a model's full name.",
				Help: "Type a shortcut after /model.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "agent.aliases",
					Service: "icebath.plugins.agent.v1.AgentService",
					RPCs:    []string{"Aliases", "SaveAlias", "RemoveAlias"},
					Label:   "Model shortcuts",
				},
				Entry: &config.Entry{Noun: "shortcut", Name: "Shortcut name", Fields: []config.Setting{
					{Key: "model", Title: "Model", About: "Model selected by this shortcut.", Default: "", Picks: providerconfig.PickModel, Need: true},
					{Key: "provider", Title: "Provider", About: "The provider that runs the model.", Help: "Leave empty to use the active provider.", Default: "", Empty: true,
						Picks: providerconfig.PickProvider},
					{Key: "base_url", Title: "Address", About: "Custom model server URL.",
						Help: "Leave empty to use the provider's URL.", Default: "", Empty: true,
						Starts: []string{"http://", "https://"}, Advanced: true},
					{Key: "api_key", Title: "API key", About: "Your API key for that server.", Help: "Use ${NAME} to read from an environment variable.",
						Default: "", Secret: true, Advanced: true},
					{Key: "key_env", Title: "Key variable", About: "The environment variable containing the API key.", Default: "", Advanced: true},
				}}},
			{Key: QuickCommands, Title: "Quick commands", About: "Custom slash commands that run shell commands or other slash commands.",
				Help: "Run with /name. Shell output is displayed without being sent to the model.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "agent.quick_commands",
					Service: "icebath.plugins.agent.v1.AgentService",
					RPCs:    []string{"QuickCommands", "SaveQuickCommand", "RemoveQuickCommand"},
					Label:   "Quick commands",
				},
				Entry: &config.Entry{Noun: "quick command", Name: "Command name", Fields: []config.Setting{
					{Key: "type", Title: "Kind", About: "The command's action.", Default: QuickExec, Options: config.Options(
						config.Option{Value: QuickExec, Title: "Shell command", About: "Runs a shell command and shows the output"},
						config.Option{Value: QuickAlias, Title: "Shortcut", About: "Runs another slash command"},
					)},
					{Key: "command", Title: "Command", About: "Shell or slash command to run.",
						Default: "", Need: true},
					{Key: "description", Title: "Description", About: "Description shown in the command list.",
						Help: "Leave empty to show the command itself.", Default: "", Empty: true},
				}}},
			{Key: ImageInput, Title: "Image input", About: "How to send attached images to the model.", Default: auxiliary.ImagesAuto, Advanced: true,
				Options: config.Options(
					config.Option{Value: auxiliary.ImagesAuto, Title: "Automatic", About: "Send images directly when supported, descriptions otherwise"},
					config.Option{Value: auxiliary.ImagesNative, Title: "Original"},
					config.Option{Value: auxiliary.ImagesText, Title: "Describe", About: "Described in words by the image analysis model"},
				)},
			{Key: ReplayImages, Title: "Image history", About: "Earlier images to include in each request.", Default: 3,
				Counts: "images", Least: config.Num(0), Advanced: true},
			{Key: AttachStorage, Title: "Attached file storage", About: "Where files attached from outside the session folder are copied.",
				Help:    "Files already inside the session folder are never copied. A copy in the session folder keeps references relative to it.",
				Default: AttachProfile, Advanced: true,
				Options: config.Options(
					config.Option{Value: AttachProfile, Title: "Profile", About: "A profile folder that sandboxes can also read"},
					config.Option{Value: AttachWorkspace, Title: "Session folder", About: "A hidden folder inside the session folder"},
				)},
			{Key: APIMaxRetries, Title: "Retries", About: "Retry limit for failed provider requests.", Default: 3,
				Counts: "retries", Advanced: true},
			{Key: FallbackStayPut, Title: "Rate limit wait", About: "Maximum wait for the primary model's rate limit.",
				Help: "Switch to fallback models for longer rate limits.", Default: time.Duration(0), Min: config.Bound(0),
				Advanced: true},
			{Key: RecoveryTries, Title: "Recovery attempts", About: "Recovery attempts after all retries and fallbacks fail.",
				Help: "Waits 15–60 seconds between attempts during overloads, rate limits, outages and connection failures.", Default: 5,
				Counts: "tries", Least: config.Num(0), Apply: config.NextMessage, Advanced: true},
			{Key: RecoveryWait, Title: "Recovery wait", About: "Total time allowed for provider recovery.",
				Help: "If a rate limit exceeds this wait, end the reply and show when it resets.", Default: 10 * time.Minute,
				Empty: true, Min: config.Bound(time.Second), Apply: config.NextMessage, Advanced: true},
			{Key: RecoveryUnattended, Title: "Unattended recovery wait", About: "Total recovery time for unattended work.",
				Help: "Applies to scheduled jobs, webhooks, batch rows and subagents. Their own timeouts may shorten this limit.", Default: 3 * time.Minute,
				Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: RunBudget, Title: "Reply time limit", About: "Time allowed before asking the agent to finish the reply.",
				Help: "The agent is warned when 80% of the time has passed.", Default: time.Duration(0), Empty: true, Min: config.Bound(time.Second),
				Apply: config.NextMessage, Advanced: true},
			{Key: TurnLiveness, Title: "Stall limit", About: "Time without progress before a reply is stopped.",
				Help:    "The stopped reply releases the session so it can be resumed. Set 0 to disable.",
				Default: 10 * time.Minute, Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: TurnLivenessPoll, Title: "Stall check", About: "How often a running reply is checked for progress.",
				Help: "A shorter interval notices a stalled reply sooner.", Default: 15 * time.Second, Min: config.Bound(10 * time.Millisecond),
				Apply: config.NextMessage, Advanced: true},
			{Key: BudgetWarning, Title: "Step warning", About: "Percentage of the step limit that triggers a reminder to save progress.",
				Default: 0.0, Empty: true, Counts: config.Share, Least: config.Num(0.01), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: StallGuards, Title: "Stop when stuck", About: "Stop repeated tool calls that make no progress.",
				Help: "Also resume replies that end with an announced action or an incomplete fragment.", Default: true,
				Apply: config.NextMessage, Advanced: true},
			{Key: IntentAck, Title: "Continue after intent", About: "Continue when a reply only announces an action.",
				Help: "Automatic enables this for the Codex request format. Set a list of model ids to enable it for those models only.", Default: GuidanceAuto, Apply: config.NextMessage, Advanced: true, Options: config.Options(
					config.Option{Value: GuidanceAuto, Title: "Automatic", About: "Enabled for the Codex request format"},
					config.Option{Value: GuidanceAlways, Title: "Always", About: "Enabled for all models"},
					config.Option{Value: GuidanceNever, Title: "Never", About: "Disabled for all models"},
				)},
			{Key: EmptyGuard, Title: "Limit blank reply retries", About: "Limit retries for expensive or repeated blank replies.",
				Help: "Blank replies normally get three retries. When enabled, allow one retry at the cost limit and stop after two identical blank replies.", Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: EmptyThreshold, Title: "Retry cost limit", About: "Cost per attempt in dollars that limits a blank reply to one retry.",
				Help: "Each retry is billed in full. Large contexts can be expensive.", Default: 0.25, Counts: "dollars",
				Least: config.Num(0.01), Apply: config.NextMessage, Advanced: true},
			{Key: HealEscalation, Title: "Repair alarm", About: "Repairs of blank messages within ten minutes before the session is warned.",
				Help: "A session that keeps needing repairs has a damaged transcript and should be restarted. Set 0 to disable.", Default: 3,
				Counts: "repairs", Least: config.Num(0), Clamp: true, Apply: config.NextMessage, Advanced: true},
			{Key: ToolBatchTimeout, Title: "Tool batch limit", About: "Timeout for parallel tool calls.",
				Default: ToolLimit, Empty: true, Min: config.Bound(time.Second), Apply: config.NextMessage, Advanced: true},
			{Key: ToolCallTimeout, Title: "Single tool limit", About: "Timeout for a single tool call.", Default: time.Duration(0),
				Empty: true, Follows: ToolBatchTimeout, Min: config.Bound(time.Second), Apply: config.NextMessage, Advanced: true},
			{Key: ClarifyTimeout, Title: "Response timeout", About: "Time allowed to answer the agent's question.", Default: 90 * time.Second,
				Empty: true, Min: config.Bound(time.Second), Advanced: true},
			{Key: DumpRequests, Title: "Save model requests", About: "Write each model request to a file before it is sent.",
				Help:    "Failed requests are always saved. Files contain the full prompt, with keys masked, in the profile's logs folder.",
				Default: false, Env: []string{"ICEBATH_DUMP_REQUESTS"}, Apply: config.NextMessage, Advanced: true},
		},
	}
}

// loops returns the tool-loop guardrail settings section.
func loops() config.Section {
	return config.Section{
		Key:    LoopKey,
		Parent: Key,
		Title:  "Tool loops",
		About:  "Detect and stop repetitive tool calls",
		Order:  20,
		Settings: []config.Setting{
			{Key: LoopWarnings, Title: "Warn the agent", About: "Warn the agent when it seems stuck calling the same tools.", Default: true,
				Apply: config.NextMessage},
			{Key: LoopHardStop, Title: "Stop the reply", About: "Stop a reply that is stuck in a tool loop.", Default: false, Apply: config.NextMessage},
			{Key: LoopUnattendedHardStop, Title: "Stop unattended loops", About: "Stop repetitive tool calls in chat apps and scheduled jobs.",
				Default: true, Apply: config.NextMessage},
			{Key: LoopMaxWebSearches, Title: "Searches per reply", About: "Maximum web searches per reply.", Default: 50,
				Empty: true, Counts: "searches", Least: config.Num(1), Apply: config.NextMessage},
			{Key: LoopMaxSubagents, Title: "Subagents per reply", About: "Maximum subagents per reply.", Default: 50,
				Empty: true, Counts: "subagents", Least: config.Num(1), Apply: config.NextMessage},
			{Key: LoopWarnExactFailure, Title: "Warn after same failure", About: "Identical failed calls before warning the agent.",
				Default: 2, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopWarnSameToolFailure, Title: "Warn after tool failures", About: "Failed calls to one tool before warning the agent.",
				Default: 3, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopWarnNoProgress, Title: "Warn after no progress", About: "Read-only calls without new information before warning the agent.",
				Default: 2, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopExactFailure, Title: "Stop after same failure", About: "Identical failed calls before stopping the reply.",
				Default: 5, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopSameToolFailure, Title: "Stop after tool failures", About: "Failed calls to one tool before stopping the reply.",
				Default: 8, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopNoProgress, Title: "Stop after no progress", About: "Read-only calls without new information before stopping the reply.",
				Default: 5, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
		},
	}
}

// prompt returns the prompt configuration section with profile personalities and app choices.
func prompt(personalities, apps func() []config.Option) config.Section {
	guidance := config.Options(
		config.Option{Value: GuidanceAuto, Title: "Automatic", About: "Enabled where needed"},
		config.Option{Value: GuidanceAlways, Title: "Always", About: "Enabled for all models"},
		config.Option{Value: GuidanceNever, Title: "Never", About: "Disabled for all models"},
	)
	return config.Section{
		Key:    PromptKey,
		Parent: Key,
		Title:  "Prompt",
		About:  "Agent instructions",
		Order:  10,
		Settings: []config.Setting{
			{Key: Personality, Title: "Personality", About: "Personality used for replies.", Default: "", Empty: true,
				Slash: "personality", Apply: config.NewSessions, Options: personalities},
			{Key: Personalities, Title: "Custom personalities", About: "Named personalities you can select.", Default: map[string]any{},
				Custom: true,
				Domain: &config.Domain{
					Domain:  "agent.personalities",
					Service: "icebath.plugins.agent.v1.AgentService",
					RPCs:    []string{"Personalities", "SavePersonality", "RemovePersonality"},
					Label:   "Personalities",
				},
				Entry: &config.Entry{Noun: "personality", Name: "Personality name", Fields: []config.Setting{
					{Key: "description", Title: "Description", About: "Short description shown in the personality picker.", Default: ""},
					{Key: "system_prompt", Title: "Instructions", About: "Instructions defining the agent's role and behavior.", Default: ""},
					{Key: "tone", Title: "Tone", About: "The agent's tone.", Default: ""},
					{Key: "style", Title: "Style", About: "Reply style.", Default: ""},
				}}},
			{Key: SystemPrompt, Title: "Custom instructions", About: "Instructions added to every session.",
				Help: "A selected personality replaces these instructions.", Default: "", Apply: config.NextMessage},
			{Key: ChatInstructions, Title: "Chat instructions", About: "Extra instructions from the chat app's rules.",
				Default: "", Internal: true},
			{Key: CodingInstructions, Title: "Coding rules", About: "Custom rules for coding tasks.", Default: []string{},
				Split: config.SplitLines, Apply: config.NewSessions},
			{Key: IgnoreRules, Title: "Skip project rules", About: "Exclude project instruction files and SOUL.md from the prompt.",
				Default: false, Env: []string{"ICEBATH_IGNORE_RULES"}, Apply: config.NextMessage},
			{Key: CodingContext, Title: "Coding mode", About: "When to include coding guidance.",
				Default: CodingAuto, Advanced: true, Options: config.Options(
					config.Option{Value: CodingAuto, Title: "Automatic", About: "Coding advice inside code projects"},
					config.Option{Value: CodingFocus, Title: "Focused", About: "Concise coding guidance within projects"},
					config.Option{Value: CodingOn, Title: "Always", About: "Coding advice everywhere"},
					config.Option{Value: CodingOff, Title: "Never", About: "No coding advice"},
				)},
			{Key: ToolUseEnforcement, Title: "Encourage tool use", About: "Encourage the model to act using tools.",
				Help: "Automatic enables this until the model has replied in the session, and again after it announces an action without " +
					"calling a tool. Set a list of model ids to enable it for those models only.", Default: GuidanceAuto, Options: guidance, Apply: config.NewSessions, Advanced: true},
			{Key: ExecutionGuidance, Title: "Action guidance", About: "Include guidance on acting and completing tasks.",
				Help: "Automatic enables this until the model has replied in the session, and again after it announces an action without " +
					"calling a tool. Set a list of model ids to enable it for those models only.", Default: GuidanceAuto, Options: guidance, Apply: config.NewSessions, Advanced: true},
			{Key: TaskCompletionGuidance, Title: "Task completion", About: "Remind the agent to finish a task before it stops.", Default: true,
				Apply: config.NewSessions, Advanced: true},
			{Key: ParallelToolCallGuidance, Title: "Parallel tool calls", About: "Encourage independent tool calls to run in parallel.",
				Default: true, Apply: config.NewSessions, Advanced: true},
			{Key: EnvironmentProbe, Title: "Check Python setup", About: "Inspect available Python tools before the first reply.",
				Default: true, Apply: config.NewSessions, Advanced: true},
			{Key: ContextFileMaxChars, Title: "Project file limit", About: "Maximum project instruction text included in the prompt.",
				Help: "Leave empty to allocate part of the model's context window.", Default: 0, Empty: true, Counts: "characters", Least: config.Num(1),
				Apply: config.NewSessions, Advanced: true},
			{Key: ContextFileReadTimeout, Title: "Project file wait", About: "Timeout for reading a project instruction file.",
				Default: ContextFileWait, Min: config.Bound(time.Second), Apply: config.NewSessions, Advanced: true},
			{Key: SubdirectoryHints, Title: "Folder hints", About: "Load folder instructions when a tool first accesses the folder.",
				Help:    "Instructions appear in the tool result without changing the prompt.",
				Default: true, Apply: config.NextMessage},
			{Key: PlatformHints, Title: "App formatting", About: "Customize formatting guidance for each app.",
				Default: map[string]any{}, Apply: config.NewSessions, Advanced: true,
				Entry: &config.Entry{Noun: "app", Names: apps, Fields: []config.Setting{
					{Key: "replace", Title: "Replacement", About: "Replace the built-in guidance.", Help: "Leave empty to keep the built-in guidance.",
						Default: "", Empty: true},
					{Key: "append", Title: "Addition", About: "Append to the guidance.", Default: ""},
				}}},
			{Key: PassSessionID, Title: "Share session ID", About: "Include the session ID in the prompt.", Default: false, Apply: config.NextMessage,
				Advanced: true},
			{Key: PrefillMessagesFile, Title: "Example messages file", About: "JSON file of example messages prepended to each session.",
				Default: "", Env: []string{"ICEBATH_PREFILL_MESSAGES_FILE"}, Apply: config.NewSessions, Advanced: true,
				Path: &config.Path{Kind: config.PathFile, Exists: true}},
		},
	}
}

// Apps returns the built-in icebath clients that receive client-specific formatting guidance.
func Apps() []config.Option {
	return []config.Option{
		{Value: "tui", Title: "Terminal app", About: "The terminal interface"},
		{Value: "cli", Title: "Command line", About: "Sessions run from the command line"},
		{Value: "cron", Title: "Jobs", About: "Unattended scheduled jobs"},
		{Value: "api_server", Title: "API server", About: "Apps that reach icebath through the API"},
		{Value: "acp", Title: "Code editor", About: "Editors that reach icebath over the Agent Client Protocol"},
		{Value: "mcp", Title: "MCP clients", About: "Programs that use icebath as an MCP server"},
	}
}

// BusyChoices returns the options for Enter while busy, with the default first.
func BusyChoices() []config.Option {
	return []config.Option{
		{Value: BusySteer, Title: "Steer", About: "The agent and any subagents read your message at their next step"},
		{Value: BusyQueue, Title: "Queue", About: "Queue your message until the reply ends"},
		{Value: BusyInterrupt, Title: "Interrupt", About: "Interrupt the reply with your message right away"},
	}
}

// BusyTitle returns the display title for a busy mode, falling back to the default mode title.
func BusyTitle(mode string) string {
	for _, choice := range BusyChoices() {
		if choice.Value == mode {
			return choice.Title
		}
	}
	return BusyTitle(BusyInterrupt)
}

// MixtureNames returns sorted names of configured mixture presets.
func MixtureNames(values *config.Config) []string {
	presets, _ := values.Get(MixturePresets).(map[string]any)
	return slices.Sorted(maps.Keys(presets))
}

// mixtureChoices lists enabled mixtures, plus any disabled mixture currently selected by key.
func mixtureChoices(values *config.Config, key string) func() []config.Option {
	return func() []config.Option {
		var options []config.Option
		presets, _ := values.Get(MixturePresets).(map[string]any)
		for _, name := range MixtureNames(values) {
			entry, _ := presets[name].(map[string]any)
			switch {
			case entry[MixEnabled] == nil || cast.ToBool(entry[MixEnabled]):
				options = append(options, config.Option{Value: name, Title: name})
			case strings.EqualFold(values.GetString(key), name):
				options = append(options, config.Option{Value: name, Title: name, About: "Turned off in Mixtures"})
			}
		}
		return options
	}
}

// ownMixtures builds the default mixture preset from configured providers when two or more have default models.
func ownMixtures(own []provider.Kept) map[string]any {
	acting := map[string]any{}
	var advisers []any
	for _, kept := range own {
		switch {
		case kept.Model == "":
		case len(acting) == 0:
			acting = map[string]any{MixProvider: kept.ID, MixModel: kept.Model, MixEnabled: true}
		default:
			advisers = append(advisers, kept.ID+":"+kept.Model)
		}
	}
	if len(advisers) == 0 {
		return map[string]any{}
	}
	acting[MixAdvisers] = advisers
	return map[string]any{DefaultMixture: acting}
}

// mixtures returns the mixture-of-agents configuration section.
func (s sections) mixtures(values *config.Config) config.Section {
	limit := time.Second
	var own []provider.Kept
	if s.instances != nil {
		own = s.instances(values)
	}
	return config.Section{
		Key:    Mixtures,
		Parent: Key,
		Area:   true,
		Title:  "Mixtures",
		About:  "Models that advise the agent before it answers",
		Group:  config.GroupModels,
		Order:  25,
		Settings: []config.Setting{
			{Key: MixtureActive, Title: "Mixture", About: "Default mixture for replies.",
				Help: "Pick a preset in session settings or here.", Default: "",
				Empty: true, Apply: config.NewSessions, Options: mixtureChoices(values, MixtureActive)},
			{Key: MixtureDefault, Title: "Default", About: "Default mixture for /moa.",
				Help: "Leave empty to use the first mixture that is on and has an acting model.", Default: "", Empty: true,
				Options: mixtureChoices(values, MixtureDefault)},
			{Key: MixturePresets, Title: "Saved mixtures", About: "Adviser models and an acting model.",
				Help:    "Advisers review the session and suggest actions. The acting model uses their advice to do the work.",
				Default: ownMixtures(own), Entry: &config.Entry{Noun: "mixture", Name: "Name", Fields: []config.Setting{
					{Key: MixModel, Title: "Acting model", About: "Model that acts on the advisers' suggestions.", Default: "",
						Picks: providerconfig.PickModel, Need: true},
					{Key: MixProvider, Title: "Provider", About: "The provider that runs the acting model.",
						Help: "Leave empty to use the acting model's provider, or the session provider.", Default: "", Empty: true,
						Picks: providerconfig.PickProvider},
					{Key: MixAdvisers, Title: "Advisers", About: "Models consulted before the acting model runs.", Default: []string{},
						Empty: true, Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "adviser"}},
					{Key: MixEnabled, Title: "On", About: "Enable this mixture.", Default: true},
					{Key: MixEffort, Title: "Acting effort", About: "Reasoning effort for the acting model.", Help: "Leave empty to use the session's reasoning effort.", Default: "", Empty: true,
						Options: provider.EffortChoices},
					{Key: MixAdviceEffort, Title: "Advice effort", About: "Reasoning effort for adviser models.", Help: "Leave empty to use each model's default.", Default: "", Empty: true,
						Options: provider.EffortChoices, Advanced: true},
					{Key: MixCadence, Title: "Advice frequency", About: "When to consult the advisers.", Default: CadenceMessage, Options: config.Options(
						config.Option{Value: CadenceMessage, Title: "Message", About: "Once for each message you send"},
						config.Option{Value: CadenceStep, Title: "Step", About: "Before every model call in a reply"},
						config.Option{Value: CadenceEvery, Title: "Interval", About: "At the configured step interval"},
					), Advanced: true},
					{Key: MixEvery, Title: "Step interval", About: "Model calls between adviser consultations.", Default: 2,
						Counts: "calls", Least: config.Num(2), Advanced: true},
					{Key: MixMissing, Title: "Missing advice", About: "Tell the acting model which advisers failed to respond.",
						Default: MissingLoud, Options: config.Options(
							config.Option{Value: MissingLoud, Title: "Report", About: "List the advisers that failed"},
							config.Option{Value: MissingSilent, Title: "Ignore", About: "Use available advice without reporting failures"},
						), Advanced: true},
					{Key: MixAdviceTemp, Title: "Advice temperature", About: "Sampling temperature for adviser responses.", Help: "Leave empty to use each model's default.", Default: 0.0,
						Empty: true,
						Least: config.Num(0.01), Most: config.Num(2), Advanced: true},
					{Key: MixActingTemp, Title: "Acting temperature", About: "Sampling temperature for the acting model's responses.", Help: "Leave empty to use the model's default.", Default: 0.0,
						Empty: true,
						Least: config.Num(0.01), Most: config.Num(2), Advanced: true},
					{Key: MixAdviceTime, Title: "Advice time limit", About: "Timeout per adviser.", Default: time.Duration(0),
						Empty: true, Follows: auxiliaryconfig.Key + "." + AdviceTask + "." + auxiliaryconfig.Timeout, Min: &limit, Advanced: true},
				}}},
			{Key: MixturePrivacy, Title: "Privacy", About: "Where to redact private details in advice.", Default: PrivacyOff,
				Help: "Email addresses, phone numbers and secrets are masked.", Options: config.Options(
					config.Option{Value: PrivacyOff, Title: "Off"},
					config.Option{Value: PrivacyDisplay, Title: "On screen", About: "Redact in the session display"},
					config.Option{Value: PrivacyFull, Title: "Everywhere", About: "Redact on screen and before sending to the acting model"},
				), Advanced: true},
			{Key: MixtureTraces, Title: "Records", About: "Save each round of advice to a file.", Default: false, Advanced: true},
			{Key: MixtureTraceDir, Title: "Record folder", About: "Folder for advice records.", Default: TraceFolder,
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
		},
	}
}
