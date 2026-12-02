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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Choices read from the settings of the profile shown, the one a page or a write is about
type choices func(values *config.Config) func() []config.Option

// Providers of the profile of the values as its settings file keeps them, in its order, read without looking through any section
type instances func(values *config.Config) []provider.Kept

// Registers the settings of the agent. Those whose choices are things of the profile, its providers, its personalities and its chat apps,
// are made for the profile whose settings are read, so the choices and the checks behind them are that profile's; so is the mixture made
// of its models. How the chats of the terminal app show, what they do while the agent works and how a chat run of the command line prints
// are the same for every profile: fixed sections at the top, each under a key of its own, as a key under the agent's follows the profile
func Register(cfg *config.Config, providers, personalities choices, own instances, chats choices) {
	cfg.Register(sections{providers: providers, personalities: personalities, instances: own, chats: chats})
	cfg.Register(config.Sections{display(), working(), printed()})
}

// Sections of the agent, of its mixtures, of its prompt and of its guards of tool loops, made for the profile of the values: those under the
// agent are made with it, since a fixed section can't sit under one that comes and goes
type sections struct {
	providers, personalities choices
	instances                instances
	// The chat apps of the profile, nil where there are none to name
	chats choices
}

func (s sections) Sections(values *config.Config) []config.Section {
	return []config.Section{s.agent(values), s.mixtures(values), prompt(s.personalities(values), s.apps(values)), loops()}
}

// Apps icebath runs sessions in, by the name a session's app has, with what a person calls each: those of icebath itself, then the
// chat apps of the profile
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
		About: "The model that answers you and how it works",
		Group: config.GroupModels,
		Order: 20,
		Settings: []config.Setting{
			{Key: Provider, Title: "Provider", About: "The provider that new chats use.", Default: "", Picks: providerconfig.PickProvider, Custom: true,
				Apply: config.NewSessions, Options: func() []config.Option {
					return append([]config.Option{{Title: "First connected", About: "The first provider icebath finds an account or key for"}},
						providers()...)
				}},
			{Key: Model, Title: "Model", About: "The model that new chats use.", Default: "", Zero: "The provider's default", Picks: providerconfig.PickModel,
				Custom: true, Apply: config.NewSessions},
			{Key: ChatModel, Title: "Chat model", About: "The model that the rules of a chat last held the session of that chat to.", Default: "",
				Internal: true},
			{Key: ModelOnce, Title: "Model for one reply", About: "The model picked for the next reply alone, and what the chat goes back to.",
				Default: "", Internal: true},
			{Key: SaveSwitches, Title: "Save model switches", About: "Make /model change the model of new chats too, unless told otherwise.",
				Help: "/model with --session keeps a pick to the chat, and --once to the next reply. A profile with no model saves its first pick " +
					"anyway.", Default: false, Advanced: true},
			{Key: ReasoningEffort, Title: "Reasoning effort", About: "How much the model thinks before it answers.", Default: "", Picks: auxiliaryconfig.PickEffort,
				Apply: config.NewSessions, Options: func() []config.Option { return provider.EffortOptions(config.Option{Title: "The model's default"}) }},
			{Key: ReasoningOverrides, Title: "Reasoning by model", About: "How much particular models think, over Reasoning effort.",
				Help: "An entry names a model as any spelling of its name writes it, such as claude-opus-4.5. /reasoning high --model sets the " +
					"one of the model in use.", Default: map[string]any{}, Zero: "None", Apply: config.NextMessage, Advanced: true,
				Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{{Key: "", Title: "Reasoning effort",
					About: "How much the model thinks before it answers.", Default: "", Need: true, Options: provider.LadderOptions}}}},
			{Key: Fallbacks, Title: "Fallback models", About: "Models to try in order when the main model fails.", Default: []string{}, Zero: "None",
				Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "model"}},
			{Key: ServiceTier, Title: "Speed", About: "Whether the model is asked to answer faster, at a higher price, where the provider offers it.",
				Help: "OpenAI's Priority Processing and Anthropic's fast mode. Automatic is fast for the Fast window after each message you send. " +
					"Switch it with /fast.", Default: SpeedNormal, Options: SpeedChoices, Apply: config.NextMessage, Advanced: true},
			{Key: FastWindow, Title: "Fast window", About: "How long Automatic speed stays fast after each message you send.",
				Help:    "First reply only uses it on the first reply of a chat. Steering a reply, or answering a question the agent asks, starts it again.",
				Default: time.Minute, Zero: "Never fast", Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: BusyInputMode, Title: "Enter while busy", About: "What happens to a message you send while the agent is working.", Default: BusySteer,
				Apply: config.NewSessions, Options: BusyChoices},
			{Key: BusyChatMode, Title: "Chat message while busy", About: "What happens to a message written in a chat app while the agent works.",
				Help: "Such as a message on Telegram or Slack. As Enter while busy says, unless one is picked here.", Default: "",
				Options: busyChatChoices, Advanced: true},
			{Key: Thinking, Title: "Reasoning display", About: "How the reasoning of the model is shown in the chat.", Default: ThinkingFolded,
				Options: config.Options(
					config.Option{Value: ThinkingHidden, Title: "Hidden", About: "Not shown"},
					config.Option{Value: ThinkingFolded, Title: "Collapsed", About: "One line that you can click to open"},
					config.Option{Value: ThinkingOpen, Title: "Expanded", About: "Shown in full"},
				)},
			{Key: Splash, Title: "Splash", About: "Show the backdrop when a new chat opens.", Default: true},
			{Key: TurnSummary, Title: "Reply summary", About: "Close each reply with a line of what the agent did and how long it took.",
				Help: "Edits with their lines, commands, reads, searches and other tools, the time, the tokens and the cost. Shown for a reply " +
					"that used tools or took 2 seconds.", Default: true, Advanced: true},
			{Key: FailedEdits, Title: "Report failed edits", About: "List the files the agent failed to edit under the reply it ends with.",
				Help: "Shown to you and in chat apps, never sent to the model. An edit made good later, or a file changed since, is left " +
					"out.", Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: ExplainEndings, Title: "Explain odd endings", About: "Say why a reply ended with no answer, and what to do next.",
				Help:    "Such as the safety filter of the provider holding it back. Shown to you and in chat apps, never sent to the model.",
				Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: MaxTurns, Title: "Max steps", About: "The most model calls the agent may make for one reply.", Default: 0, Zero: "No limit", Counts: "calls",
				Apply: config.NextMessage},
			{Key: GoalsMaxTurns, Title: "Goal turns", About: "How many turns the agent may spend on a goal set with /goal before it pauses.",
				Help: "Use /goal resume to give a paused goal the same number again.", Default: 20, Counts: "turns", Least: config.Num(1),
				Apply: config.NextMessage, Advanced: true},
			{Key: Aliases, Title: "Model shortcuts", About: "Short names you can use in place of a model's full name.",
				Help: "Type a shortcut with /model, such as /model fast.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "shortcut", Name: "Shortcut name", Fields: []config.Setting{
					{Key: "model", Title: "Model", About: "The model the shortcut stands for.", Default: "", Picks: providerconfig.PickModel, Need: true},
					{Key: "provider", Title: "Provider", About: "The provider that runs the model.", Default: "", Zero: "As new chats",
						Picks: providerconfig.PickProvider},
					{Key: "base_url", Title: "Address", About: "The address of a server of your own that runs the model.",
						Help: "Such as http://localhost:8080/v1.", Default: "", Zero: "The provider's address", Starts: []string{"http://", "https://"},
						Advanced: true},
					{Key: "api_key", Title: "API key", About: "Your API key for that server.", Help: "Write ${NAME} to read it from a variable.",
						Default: "", Secret: true, Advanced: true},
					{Key: "key_env", Title: "Key variable", About: "The environment variable that holds the API key.", Help: "Such as MY_SERVER_KEY.",
						Default: "", Advanced: true},
				}}},
			{Key: QuickCommands, Title: "Quick commands", About: "Slash commands of your own that run a shell command or stand for another command.",
				Help: "Type /name to run one. A shell command's output is shown without the model seeing it.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "quick command", Name: "Command name", Fields: []config.Setting{
					{Key: "type", Title: "Kind", About: "What the command does.", Default: QuickExec, Options: config.Options(
						config.Option{Value: QuickExec, Title: "Shell command", About: "Runs a shell command and shows its output"},
						config.Option{Value: QuickAlias, Title: "Shortcut", About: "Runs another slash command"},
					)},
					{Key: "command", Title: "Command", About: "The shell command to run, or the slash command it stands for.",
						Help: "Such as git status, or /model fast.", Default: "", Need: true},
					{Key: "description", Title: "Description", About: "The words the slash list shows for the command.",
						Help: "Such as Show the git status.", Default: "", Zero: "The command itself"},
				}}},
			{Key: ContextLength, Title: "Context window", About: "How much text the model can read at once.",
				Help: "Set this only when icebath gets the size wrong.", Default: 0, Zero: "Automatic", Counts: "tokens", Least: config.Num(0), Advanced: true},
			{Key: ImageInput, Title: "Image input", About: "How the images you attach reach the model.", Default: auxiliary.ImagesAuto, Advanced: true,
				Options: config.Options(
					config.Option{Value: auxiliary.ImagesAuto, Title: "Automatic", About: "Sent as they are to a model that sees images, else described"},
					config.Option{Value: auxiliary.ImagesNative, Title: "Send as they are", About: "Sent to the model itself"},
					config.Option{Value: auxiliary.ImagesText, Title: "Describe", About: "Described in words by the image analysis model"},
				)},
			{Key: SupportsVision, Title: "Model sees images", About: "Whether the model can look at images.", Default: "", Advanced: true,
				Options: config.Options(
					config.Option{Title: "Automatic", About: "Found from what icebath knows of the model"},
					config.Option{Value: Sees, Title: "Yes"},
					config.Option{Value: Blind, Title: "No"},
				)},
			{Key: ReplayImages, Title: "Images shown again", About: "How many earlier images the model is shown again with each request.", Default: 3,
				Counts: "images", Least: config.Num(0), Advanced: true},
			{Key: APIMaxRetries, Title: "Retries", About: "How many times a failed request to the provider is tried again.", Default: 3,
				Counts: "retries", Advanced: true},
			{Key: FallbackStayPut, Title: "Rate limit wait", About: "The longest rate limit on the main model that the agent waits out.",
				Help: "A rate limit that lasts longer moves the agent to the fallback models.", Default: time.Duration(0), Zero: "Switch at once",
				Min: config.Bound(0), Advanced: true},
			{Key: RecoveryTries, Title: "Recovery tries", About: "How many times the agent waits and tries again once every retry and fallback failed.",
				Help: "Overloads, rate limits, outages and lost connections are waited out, from 15 seconds up to a minute at a time.", Default: 5,
				Zero: "Off", Counts: "tries", Least: config.Num(0), Apply: config.NextMessage, Advanced: true},
			{Key: RecoveryWait, Title: "Recovery wait", About: "The longest the agent waits in all for a provider that keeps failing.",
				Help: "A rate limit that lifts later than this ends the reply at once, saying when it lifts.", Default: 10 * time.Minute,
				Zero: "No limit", Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: RecoveryUnattended, Title: "Unattended recovery wait", About: "The longest work nobody watches waits in all for a failing provider.",
				Help: "Scheduled jobs, webhooks, batch rows and subagents. A time limit of the work shortens it further.", Default: 3 * time.Minute,
				Zero: "No waiting", Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: RunBudget, Title: "Reply time limit", About: "How long one reply may take before the agent is told to wrap up.",
				Help: "The agent is warned when 80% of the time has passed.", Default: time.Duration(0), Null: "no limit", Zero: "No limit",
				Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: BudgetWarning, Title: "Step warning point", About: "The part of the step limit at which the agent is told to save its progress.",
				Default: 0.0, Zero: "Off", Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: StallGuards, Title: "Stop when stuck", About: "Stop the agent when it repeats the same calls and gets nowhere.",
				Help: "It also sends the agent back to work when a reply ends on a step it announced, or on a stray fragment.", Default: true,
				Apply: config.NextMessage, Advanced: true},
			{Key: IntentAck, Title: "Continue after intent", About: "Whether the agent goes on when a reply only says what it will do.",
				Help: "Automatic is on for models on the Codex request format. A list of parts of model names in the settings file turns it " +
					"on for those models.", Default: GuidanceAuto, Apply: config.NextMessage, Advanced: true, Options: config.Options(
					config.Option{Value: GuidanceAuto, Title: "Automatic", About: "On for models on the Codex request format"},
					config.Option{Value: GuidanceAlways, Title: "Always", About: "On for every model"},
					config.Option{Value: GuidanceNever, Title: "Never", About: "Off for every model"},
				)},
			{Key: EmptyGuard, Title: "Guard silent retries", About: "Ask a reply of nothing again fewer times when it costs much or repeats.",
				Help: "A reply of nothing is asked again three times. On, once alone when one try costs Retry cost limit or more, and no more " +
					"once the same nothing came twice.", Default: true, Apply: config.NextMessage, Advanced: true},
			{Key: EmptyThreshold, Title: "Retry cost limit", About: "Dollars one try may cost before a reply of nothing is asked again only once.",
				Help: "Each try is paid in full, so a model with a large context costs much. Must be above zero, or 0.25 is used.", Default: 0.25,
				Counts: "dollars", Least: config.Num(0), Apply: config.NextMessage, Advanced: true},
			{Key: ToolBatchTimeout, Title: "Tool batch limit", About: "The longest a batch of tool calls that run at the same time may take.",
				Default: 7 * time.Minute, Zero: "No limit", Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: ToolCallTimeout, Title: "Single tool limit", About: "The longest one tool call that runs on its own may take.", Default: time.Duration(0),
				Null: "the batch limit", Zero: "No limit", Min: config.Bound(0), Apply: config.NextMessage, Advanced: true},
			{Key: ClarifyTimeout, Title: "Question wait", About: "How long the agent waits when it asks you a question.", Default: time.Hour,
				Zero: "Forever", Advanced: true},
		},
	}
}

// Section of the guards of tool loops
func loops() config.Section {
	return config.Section{
		Key:    LoopKey,
		Parent: Key,
		Title:  "Tool loops",
		About:  "How the agent is warned and stopped when it loops on tools",
		Order:  20,
		Settings: []config.Setting{
			{Key: LoopWarnings, Title: "Warn the agent", About: "Warn the agent when it seems stuck calling the same tools.", Default: true,
				Apply: config.NextMessage},
			{Key: LoopHardStop, Title: "Stop the reply", About: "Stop a reply that is stuck in a tool loop.", Default: false, Apply: config.NextMessage},
			{Key: LoopUnattendedHardStop, Title: "Always stop unattended", About: "Stop tool loops in chat apps and scheduled jobs, where nobody watches.",
				Default: true, Apply: config.NextMessage},
			{Key: LoopMaxWebSearches, Title: "Searches per reply", About: "The most web searches the agent may make in one reply.", Default: 50,
				Zero: "No limit", Counts: "searches", Least: config.Num(0), Apply: config.NextMessage},
			{Key: LoopMaxSubagents, Title: "Subagents per reply", About: "The most subagents the agent may start in one reply.", Default: 50,
				Zero: "No limit", Counts: "subagents", Least: config.Num(0), Apply: config.NextMessage},
			{Key: LoopWarnExactFailure, Title: "Warn after same failure", About: "How many times the same failing call repeats before the agent is warned.",
				Default: 2, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopWarnSameToolFailure, Title: "Warn after tool failures", About: "How many times one tool fails before the agent is warned.",
				Default: 3, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopWarnNoProgress, Title: "Warn after no progress", About: "How many times a read-only call brings nothing new before the agent is warned.",
				Default: 2, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopExactFailure, Title: "Stop after same failure", About: "How many times the same failing call repeats before the reply is stopped.",
				Default: 5, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopSameToolFailure, Title: "Stop after tool failures", About: "How many times one tool fails before the reply is stopped.",
				Default: 8, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
			{Key: LoopStopNoProgress, Title: "Stop after no progress", About: "How many times a read-only call brings nothing new before the reply is stopped.",
				Default: 5, Counts: "times", Least: config.Num(1), Apply: config.NextMessage, Advanced: true},
		},
	}
}

// Section of the agent's prompt, the personalities being those of the profile of the values
func prompt(personalities, apps func() []config.Option) config.Section {
	guidance := config.Options(
		config.Option{Value: GuidanceAuto, Title: "Automatic", About: "On for the models that need it"},
		config.Option{Value: GuidanceAlways, Title: "Always", About: "On for every model"},
		config.Option{Value: GuidanceNever, Title: "Never", About: "Off for every model"},
	)
	return config.Section{
		Key:    PromptKey,
		Parent: Key,
		Title:  "Prompt",
		About:  "The instructions and advice the agent is given",
		Order:  10,
		Settings: []config.Setting{
			{Key: Personality, Title: "Personality", About: "Which personality sets the tone the agent replies in.", Default: "", Slash: "personality",
				Apply: config.NextMessage, Options: func() []config.Option {
					return append([]config.Option{{Title: "None", About: "The agent's own tone"}}, personalities()...)
				}},
			{Key: Personalities, Title: "Your personalities", About: "Personalities of your own that you can pick by name.", Default: map[string]any{},
				Custom: true, Entry: &config.Entry{Noun: "personality", Name: "Personality name", Fields: []config.Setting{
					{Key: "description", Title: "Description", About: "A short line shown when you pick a personality.",
						Help: "Such as Calm and brief.", Default: ""},
					{Key: "system_prompt", Title: "Instructions", About: "What the agent is told to be and do.",
						Help: "Such as You are a calm assistant who answers in few words.", Default: ""},
					{Key: "tone", Title: "Tone", About: "The tone the agent speaks in.", Help: "Such as warm and patient.", Default: ""},
					{Key: "style", Title: "Style", About: "The style the agent replies in.", Help: "Such as short lists, no jokes.", Default: ""},
				}}},
			{Key: SystemPrompt, Title: "Your instructions", About: "Instructions of your own that are added to every session.",
				Help: "A personality you pick is used in place of these.", Default: "", Apply: config.NextMessage},
			{Key: ChatInstructions, Title: "Chat instructions", About: "What the session of a chat is told besides, set by the rules of that chat.",
				Default: "", Internal: true},
			{Key: CodingInstructions, Title: "Coding rules", About: "Rules of your own that the agent follows when it works on code.", Default: []string{},
				Apply: config.NewSessions},
			{Key: IgnoreRules, Title: "Skip project rules", About: "Leave project instruction files and SOUL.md out of what the agent is told.",
				Default: false, Env: []string{"ICEBATH_IGNORE_RULES"}, Apply: config.NextMessage},
			{Key: CodingContext, Title: "Coding mode", About: "Whether the agent follows coding advice when it works in a code folder.",
				Default: CodingAuto, Advanced: true, Options: config.Options(
					config.Option{Value: CodingAuto, Title: "Automatic", About: "Coding advice inside code projects"},
					config.Option{Value: CodingFocus, Title: "Focused", About: "Lean coding advice inside code projects"},
					config.Option{Value: CodingOn, Title: "Always", About: "Coding advice everywhere"},
					config.Option{Value: CodingOff, Title: "Never", About: "No coding advice"},
				)},
			{Key: ToolUseEnforcement, Title: "Tool use nudge", About: "Whether the model is pushed to use tools rather than only describe steps.",
				Default: GuidanceAuto, Options: guidance, Apply: config.NewSessions, Advanced: true},
			{Key: ExecutionGuidance, Title: "Action advice", About: "Whether the agent gets extra advice on acting and finishing work.",
				Default: GuidanceAuto, Options: guidance, Apply: config.NewSessions, Advanced: true},
			{Key: TaskCompletionGuidance, Title: "Finish tasks advice", About: "Remind the agent to finish a task before it stops.", Default: true,
				Apply: config.NewSessions, Advanced: true},
			{Key: ParallelToolCallGuidance, Title: "Parallel tools advice", About: "Tell the agent to run tool calls that don't depend on each other together.",
				Default: true, Apply: config.NewSessions, Advanced: true},
			{Key: EnvironmentProbe, Title: "Check Python setup", About: "Let the agent look at the Python tools installed before its first reply.",
				Default: true, Apply: config.NewSessions, Advanced: true},
			{Key: ContextFileMaxChars, Title: "Project file limit", About: "The most text of a project instruction file the agent is given.", Default: 0,
				Zero: "Automatic", Counts: "characters", Least: config.Num(0), Apply: config.NewSessions, Advanced: true},
			{Key: ContextFileReadTimeout, Title: "Project file wait", About: "How long icebath waits while it reads a project instruction file.",
				Default: ContextFileWait, Zero: strs.Span(ContextFileWait), Apply: config.NewSessions, Advanced: true},
			{Key: SubdirectoryHints, Title: "Folder hints", About: "Give the agent a folder's instruction files the first time a tool works in it.",
				Help:    "Such as the AGENTS.md of a subfolder. They come with the result of the tool, so the prompt itself stays the same.",
				Default: true, Apply: config.NextMessage},
			{Key: PlatformHints, Title: "Advice by app", About: "Changes to the formatting advice the agent gets in each app.",
				Default: map[string]any{}, Apply: config.NewSessions, Advanced: true,
				Entry: &config.Entry{Noun: "app", Names: apps, Fields: []config.Setting{
					{Key: "replace", Title: "Replacement", About: "Text used in place of the built-in advice.", Default: "", Zero: "The built-in advice"},
					{Key: "append", Title: "Addition", About: "Text added after the advice.", Default: ""},
				}}},
			{Key: PassSessionID, Title: "Share session ID", About: "Tell the agent the ID of its session.", Default: false, Apply: config.NextMessage,
				Advanced: true},
			{Key: PrefillMessagesFile, Title: "Example messages file", About: "A JSON file of example messages added to the start of every session.",
				Default: "", Env: []string{"ICEBATH_PREFILL_MESSAGES_FILE"}, Apply: config.NewSessions, Advanced: true,
				Path: &config.Path{Kind: config.PathFile, Exists: true}},
		},
	}
}

// Apps of icebath itself that sessions run in, by the name a session's app has, with what a person calls each: those the agent gets
// formatting advice for, which the chat apps of the profile follow in Advice by app
func Apps() []config.Option {
	return []config.Option{
		{Value: "tui", Title: "This app", About: "The terminal app"},
		{Value: "cli", Title: "Command line", About: "icebath chat in a plain terminal"},
		{Value: "cron", Title: "Jobs", About: "Jobs that run on a schedule, with nobody watching"},
		{Value: "api_server", Title: "API server", About: "Apps that reach icebath through its API"},
		{Value: "acp", Title: "Code editor", About: "Editors that reach icebath over the Agent Client Protocol"},
		{Value: "mcp", Title: "MCP clients", About: "Programs that use icebath as an MCP server"},
	}
}

// What happens to a message you send while a reply is being written: each choice of Enter while busy, the default first
func BusyChoices() []config.Option {
	return []config.Option{
		{Value: BusySteer, Title: "Added to the reply", About: "The agent and the subagents running under it read it at their next step"},
		{Value: BusyQueue, Title: "Sent after the reply", About: "Your message waits for the current reply to end"},
		{Value: BusyInterrupt, Title: "Sent at once", About: "The current reply stops and your message goes now"},
	}
}

// What happens to a message written in a chat app while a reply is being written: as Enter while busy says, or one of its choices
func busyChatChoices() []config.Option {
	return append([]config.Option{{Title: "As Enter while busy", About: "What Enter while busy says"}}, BusyChoices()...)
}

// Title of a choice of Enter while busy, every page, note and command saying it so; the default's for a value no choice has
func BusyTitle(mode string) string {
	choices := BusyChoices()
	for _, choice := range choices {
		if choice.Value == mode {
			return choice.Title
		}
	}
	return choices[0].Title
}

// How fast the model is asked to answer: each choice of Speed
func SpeedChoices() []config.Option {
	return []config.Option{
		{Value: SpeedNormal, Title: "Normal", About: "The provider's usual speed and price"},
		{Value: SpeedFast, Title: "Fast", About: "Priority processing, or the fast mode, where the model has it"},
		{Value: SpeedUltrafast, Title: "Ultrafast", About: "OpenAI's fastest tier, for the models that have it"},
		{Value: SpeedAuto, Title: "Automatic", About: "Fast for a while after each message you send"},
		{Value: SpeedCold, Title: "First reply only", About: "Fast for a while on the first reply of a chat"},
		{Value: SpeedSlow, Title: "Slow", About: "Cheaper and slower, for a chat or a job that can wait"},
	}
}

// Title of a choice of Speed, the first one's for a value no choice has
func SpeedTitle(speed string) string {
	choices := SpeedChoices()
	for _, choice := range choices {
		if choice.Value == speed {
			return choice.Title
		}
	}
	return choices[0].Title
}

// Names of the mixtures the settings hold, in order
func MixtureNames(values *config.Config) []string {
	presets, _ := values.Get(MixturePresets).(map[string]any)
	return slices.Sorted(maps.Keys(presets))
}

// Choices of a setting that names a mixture: the unset one, then each mixture that is on, by name; one turned off is offered only while the
// setting of the key names it, so what it holds stays a choice
func mixtureChoices(values *config.Config, key string, unset config.Option) func() []config.Option {
	return func() []config.Option {
		options := []config.Option{unset}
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

// The mixture a profile has before any is written, made of the models of its own providers: the model of the first acts and those of the
// others advise, each the model its provider uses when no other is picked; none while fewer than two have a model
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

// Section of the mixtures, an area of its own beside the agent, the mixture there is before any is written made of the profile's models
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
			{Key: MixtureActive, Title: "Mixture", About: "Which mixture every reply goes through.",
				Help: "Switch it for one chat in This chat or with /moa use, or send one message through a mixture with /moa.", Default: "",
				Zero: "None", Apply: config.NextMessage, Options: mixtureChoices(values, MixtureActive, config.Option{Title: "None",
					About: "The agent's own model answers alone"})},
			{Key: MixtureDefault, Title: "Default", About: "Which mixture /moa sends a message through.", Default: DefaultMixture,
				Options: mixtureChoices(values, MixtureDefault, config.Option{Title: "The first one", About: "The first mixture by name"})},
			{Key: MixturePresets, Title: "Mixtures", About: "Models that each give advice, and the model that acts on it.",
				Help:    "The advisers read the conversation and suggest what to do. The acting model reads their advice and does the work.",
				Default: ownMixtures(own), Entry: &config.Entry{Noun: "mixture", Name: "Name", Fields: []config.Setting{
					{Key: MixModel, Title: "Acting model", About: "The model that reads the advice and does the work.", Default: "",
						Picks: providerconfig.PickModel, Need: true},
					{Key: MixProvider, Title: "Provider", About: "The provider that runs the acting model.", Default: "", Zero: "As new chats",
						Picks: providerconfig.PickProvider},
					{Key: MixAdvisers, Title: "Advisers", About: "Models that each give advice before the acting model works.", Default: []string{},
						Zero: "None", Picks: providerconfig.PickModel, Ordered: true, Entry: &config.Entry{Noun: "adviser"}},
					{Key: MixEnabled, Title: "On", About: "Let replies go through this mixture.", Default: true},
					{Key: MixEffort, Title: "Acting effort", About: "How hard the acting model thinks.", Default: "",
						Options: func() []config.Option { return provider.EffortOptions(config.Option{Title: "The chat's effort"}) }},
					{Key: MixAdviceEffort, Title: "Advice effort", About: "How hard the advisers think.", Default: "",
						Options: func() []config.Option { return provider.EffortOptions(config.Option{Title: "Each model's default"}) }, Advanced: true},
					{Key: MixCadence, Title: "Asking", About: "When the advisers are asked again.", Default: CadenceMessage, Options: config.Options(
						config.Option{Value: CadenceMessage, Title: "Each message", About: "Once for each message you send"},
						config.Option{Value: CadenceStep, Title: "Each step", About: "Before every model call of a reply"},
						config.Option{Value: CadenceEvery, Title: "Every few steps", About: "Every so many model calls, as Steps between says"},
					), Advanced: true},
					{Key: MixEvery, Title: "Steps between", About: "How many model calls pass before the advisers are asked again.", Default: 2,
						Counts: "calls", Least: config.Num(2), Advanced: true},
					{Key: MixMissing, Title: "Missing advice", About: "Whether the acting model is told which advisers gave no advice.",
						Default: MissingLoud, Options: config.Options(
							config.Option{Value: MissingLoud, Title: "Tell it", About: "Name the advisers that failed"},
							config.Option{Value: MissingSilent, Title: "Stay quiet", About: "Pass on the advice that came without a note"},
						), Advanced: true},
					{Key: MixAdviceTemp, Title: "Advice temperature", About: "How varied the advice may be.", Default: 0.0,
						Zero: "Each model's default", Least: config.Num(0), Most: config.Num(2), Advanced: true},
					{Key: MixActingTemp, Title: "Acting temperature", About: "How varied the acting model may be.", Default: 0.0,
						Zero: "The model's default", Least: config.Num(0), Most: config.Num(2), Advanced: true},
					{Key: MixAdviceTime, Title: "Advice time limit", About: "How long one adviser may take.", Default: time.Duration(0),
						Zero: "As Mixture advice", Min: &limit, Advanced: true},
				}}},
			{Key: MixturePrivacy, Title: "Privacy", About: "Which private details are hidden in the advice.", Default: PrivacyOff,
				Help: "Email addresses, phone numbers and secrets are masked.", Options: config.Options(
					config.Option{Value: PrivacyOff, Title: "Off", About: "Nothing is hidden"},
					config.Option{Value: PrivacyDisplay, Title: "On screen", About: "Hidden in what the chat shows"},
					config.Option{Value: PrivacyFull, Title: "Everywhere", About: "Hidden on screen and from the acting model"},
				), Advanced: true},
			{Key: MixtureTraces, Title: "Records", About: "Write a record of each round of advice to a file.", Default: false, Advanced: true},
			{Key: MixtureTraceDir, Title: "Record folder", About: "The folder the records are written to.", Default: "",
				Zero: "In the profile", Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		},
	}
}
