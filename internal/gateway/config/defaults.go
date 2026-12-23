package config

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Chat apps",
		About: "Timeouts, receipts and chat sessions",
		Group: config.GroupSessions,
		Order: 50,
		Settings: []config.Setting{
			{Key: ConnectTimeout, Title: "Connection timeout", About: "Time allowed to connect to a chat app.",
				Help: "Retry failed connections with increasing delays.", Default: 30 * time.Second,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: DisconnectTimeout, Title: "Disconnect timeout", About: "Time allowed to disconnect during shutdown.",
				Default: 10 * time.Second, Advanced: true},
			{Key: MaxInbound, Title: "Attachment limit", About: "Maximum size of incoming attachments.",
				Help:    "Oversized files are skipped and reported to the agent. The same limit applies to the combined attachments in one message.",
				Default: 128 << 20, Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: ProgressCommand, Title: "Progress command",
				About:   "Allow /verbose to change tool progress details in a chat app.",
				Help:    "Cycles through off, new, all, verbose and log for that chat app.",
				Default: false, Advanced: true},
			{Key: ProgressTipped, Title: "Progress tip shown", About: "Whether the chat has already shown the /verbose tip.",
				Default: false, Internal: true},
			{Key: BusyAck, Title: "Message receipts", About: "Acknowledge messages received while the agent is busy.",
				Help:    "Report whether the message is queued, will be read at the next step, or interrupts the reply. App settings control activity details.",
				Default: true, Advanced: true},
			{Key: NotifyInterval, Title: "Reminder interval", About: "Time between progress reminders during long replies.",
				Help: "Each app controls whether reminders appear and what they say.", Default: 3 * time.Minute, Empty: true,
				Min: config.Bound(0), Advanced: true},
			{Key: BusyTipped, Title: "Busy tip shown", About: "Whether the chat has already shown the busy-message tip.",
				Default: false, Internal: true},
			{Key: NoticeLife, Title: "Notice expiry", About: "Time before deleting temporary notices.",
				Help: "Requires an app that supports deleting messages.", Default: time.Duration(0), Empty: true,
				Min: config.Bound(0), Advanced: true},
			{Key: StillOnly, Title: "Custom reminders only", About: "Use only custom phrases in progress reminders.",
				Default: false, Advanced: true},
			{Key: ReactionsHeard, Title: "Reaction context", About: "Include reactions to agent messages in the next reply context.",
				Help: "Requires reaction support. Reactions do not trigger replies.", Default: false},
			{Key: DeliveryLedger, Title: "Reply recovery", About: "Resend replies that a restart or a failed send left undelivered.",
				Help:    "A reply is sent again at most three times and never after a day. A resent reply starts with a note that it may arrive twice.",
				Default: true, Advanced: true},
			{Key: HumanDelayMode, Title: "Pacing", About: "Pause before sending each file in a reply.", Default: DelayOff,
				Options: config.Options(
					config.Option{Value: DelayOff, Title: "Off", About: "No pause"},
					config.Option{Value: DelayNatural, Title: "Natural", About: "A random pause of about one to two seconds"},
					config.Option{Value: DelayCustom, Title: "Custom", About: "A random pause between Shortest and Longest"},
				)},
			{Key: HumanDelayMin, Title: "Shortest", About: "Shortest pause before a file.", Help: "Used when Pacing is Custom.",
				Default: 800 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true,
				ShownWhen: &config.When{Key: HumanDelayMode, Is: []string{DelayCustom}}},
			{Key: HumanDelayMax, Title: "Longest", About: "Longest pause before a file.", Help: "Used when Pacing is Custom.",
				Default: 2500 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true,
				ShownWhen: &config.When{Key: HumanDelayMode, Is: []string{DelayCustom}}},
			{Key: TrustEnv, Title: "Use proxy settings",
				About:   "Use environment proxy and certificate settings for chat app connections.",
				Help:    "Turn off when icebath inherits a proxy its chat apps must not use.",
				Default: true, Advanced: true},
			{Key: QuietNarration, Title: "Drop silence notes", About: "Drop posts that only say the agent stays silent, such as a lone period.",
				Help:    "Keeps bots in shared chats from answering each other's silent replies. Results of scheduled runs are always sent.",
				Default: true, Advanced: true},
			{Key: JobMirror, Title: "Mirror job results", About: "Let a reply to a scheduled job result in a chat continue from it.",
				Help:    "Applies to results posted to a home chat or back to the chat the job came from. A job can choose for itself.",
				Default: false, Advanced: true},
			{Key: Tips, Title: "Command tips", About: "End the notice of a new session with a tip about a command.",
				Default: true},
			{Key: RouteDays, Title: "Chat retention", About: "Days a silent chat stays linked to a session.",
				Help:    "A chat silent for longer starts a new session on the next message. Earlier sessions stay in history. Set 0 to keep every chat.",
				Default: 90, Counts: "days", Least: config.Num(0), Advanced: true},
			{Key: StallNotice, Title: "Stall notice", About: "Time without progress before the chat is told.",
				Help:    "Applies to a running reply, which keeps running until the stall limit stops it. Set 0 to disable.",
				Default: 5 * time.Minute, Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: ReconnectAttention, Title: "Reconnect alert", About: "Time a chat app may fail to reconnect before it is flagged.",
				Help:    "Reconnecting never stops. The flag shows in the chat app list and the profile is told once. Set 0 to disable.",
				Default: 2 * time.Hour, Empty: true, Min: config.Bound(0), Advanced: true},
		},
	}, {
		Key:    SessionsKey,
		Parent: Key,
		Into:   Key,
		Title:  "Chat sessions",
		About:  "Session routing for chat apps",
		Order:  20,
		Settings: []config.Setting{
			{Key: GroupPerUser, Title: "Sessions per user", About: "Use a separate session for each user in group chats.",
				Help: "When disabled, everyone in the chat shares a session.", Default: true},
			{Key: ThreadPerUser, Title: "Thread sessions per user", About: "Use separate user sessions within threads and topics too.",
				Help: "When disabled, everyone in a thread shares a session.", Default: false, Advanced: true},
			{Key: ResetWords, Title: "Reset messages", About: "Messages that start a new chat session.",
				Help:    "Matches the entire message, ignoring case. Previous chats remain in session history.",
				Default: []string{"/new", "/reset"}, Split: config.SplitLines, Entry: &config.Entry{Noun: "word"}, Advanced: true},
			{Key: IdleReset, Title: "Idle reset", About: "Start a new session after this much chat inactivity.",
				Help: "Previous sessions remain available. Use /resume in the chat to reopen one.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: DailyResetOn, Title: "Daily reset", About: "Start new chat sessions daily at the reset hour.",
				Default: false, Advanced: true},
			{Key: DailyReset, Title: "Reset hour", About: "Hour for daily session resets, from 0 to 23.",
				Help:    "Reset on the first message after this hour if the previous message was before it.",
				Default: 4, Counts: config.Plain, Least: config.Num(0), Most: config.Num(23), Advanced: true},
			{Key: ChatContext, Title: "Chat context", About: "Include group chat messages as context.",
				Help:    "Messages that do not mention the bot are included with the next mention. They do not trigger replies.",
				Default: true},
			{Key: ContextMessages, Title: "Context messages", About: "Maximum earlier chat messages to include as context.",
				Help: "Keep this many messages per chat, replacing the oldest first.", Default: 50, Counts: "messages",
				Least: config.Num(1), Most: config.Num(200), Advanced: true},
			{Key: FollowupGrace, Title: "Interruption grace", About: "Queue messages received within this interval after a reply starts.",
				Help:    "Prevents a quick follow-up from interrupting a reply when interruption is enabled.",
				Default: 3 * time.Second, Min: config.Bound(0), Advanced: true},
			{Key: BatchDelay, Title: "Message batching", About: "Combine consecutive messages from one user within this interval.",
				Help:    "Answer a burst of messages together.",
				Default: 600 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: BatchSplitDelay, Title: "Split-message wait", About: "Wait for more parts after a message reaches the app length limit.",
				Help:    "Some apps split long messages into parts that arrive separately.",
				Default: 2 * time.Second, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: BusyGap, Title: "Busy batch interval", About: "Combine messages received within this interval while replying.",
				Help:    "Deliver the batch to the agent as one message.",
				Default: 350 * time.Millisecond, Unit: time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: BusyCap, Title: "Busy batch limit", About: "Maximum wait before delivering a batch during a reply.",
				Help: "Measured from the first message, even if more keep arriving.", Default: time.Second, Unit: time.Millisecond,
				Empty: true, Min: config.Bound(0), Advanced: true},
			{Key: MessageTimes, Title: "Message times", About: "Show the agent when each chat message was sent.",
				Help:    "Each message the agent reads starts with its date, time and time zone. The chat history keeps the message as written.",
				Default: false, Advanced: true},
			{Key: HideIDs, Title: "Hide chat IDs", About: "Show the agent digests instead of people and chat IDs.",
				Help:    "Applies to chat apps where people are mentioned by name. Messages are still routed by the real IDs.",
				Default: false, Advanced: true},
			{Key: ProfileRoutes, Title: "Profile routes", About: "Route chats to other profiles through this profile's accounts.",
				Help:    "Match chats, threads or users to a profile. More specific rules win.",
				Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "route", Fields: []config.Setting{
					{Key: RouteProfile, Title: "Profile", About: "Profile used for matching chats.", Default: "", Need: true},
					{Key: RouteApp, Title: "App", About: "Chat app name to match.", Default: "",
						Empty: true},
					{Key: RouteChat, Title: "Chat", About: "Chat ID to match.", Default: "", Empty: true},
					{Key: RouteThread, Title: "Thread", About: "Thread or topic ID to match.", Default: "",
						Empty: true},
					{Key: RouteUser, Title: "Person", About: "User ID to match.", Default: "", Empty: true},
					{Key: RouteScope, Title: "Server", About: "Server, workspace or team ID to match.", Default: "", Empty: true},
					{Key: RouteOn, Title: "Active", About: "Whether this route applies.", Default: true},
				}}},
		},
	}, {
		Key:    CleanupKey,
		Parent: Key,
		Into:   Key,
		Title:  "Long chats",
		About:  "Summarize long chats before replying",
		Order:  25,
		Settings: []config.Setting{
			{Key: CleanupLimit, Title: "Message limit", About: "Message count that triggers summarization.",
				Help:    "Chats nearing the context limit are summarized sooner. If summarization fails, include only the latest messages, up to this limit.",
				Default: 5000, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: CleanupHold, Title: "Summary wait", About: "Maximum time a new message waits for a summary.",
				Help:    "After this wait, start replying with the existing history. Replace older messages when the summary finishes.",
				Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupIdle, Title: "Stall limit", About: "Stop summarization after this much inactivity.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupCeiling, Title: "Time limit", About: "Maximum total summarization time.",
				Help: "Never less than the stall limit.", Default: 10 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupCooldown, Title: "Retry delay", About: "Delay before retrying a failed summary.",
				Help:    "Each consecutive failure triples the delay, capped at nine times the base delay and one hour.",
				Default: 5 * time.Minute, Min: config.Bound(0), Advanced: true},
		},
	}, {
		Key:    StreamingKey,
		Parent: Key,
		Into:   Key,
		Title:  "Live replies",
		About:  "Stream replies to chat apps",
		Order:  30,
		Settings: []config.Setting{
			{Key: Streaming, Title: "Stream replies", About: "Update the chat message while the agent writes a reply.",
				Help:    "When disabled, post completed replies only. Each app also has its own streaming setting.",
				Default: true},
			{Key: StreamingTransport, Title: "Method", About: "Method for displaying streamed replies.", Default: TransportAuto,
				Advanced: true, Options: config.Options(
					config.Option{Value: TransportAuto, Title: "Automatic", About: "Use drafts when supported, or edit a message otherwise"},
					config.Option{Value: TransportEdit, Title: "Edit message", About: "Update a posted message as the reply grows"},
					config.Option{Value: TransportDraft, Title: "Draft", About: "Use native drafts, and do not stream if unsupported"},
					config.Option{Value: TransportOff, Title: "Off", About: "Post the completed reply only"},
				)},
			{Key: EditInterval, Title: "Update interval", About: "Minimum time between streaming updates.",
				Help: "Avoid chat app rate limits on message edits.", Default: 800 * time.Millisecond, Unit: time.Millisecond,
				Min: config.Bound(200 * time.Millisecond), Advanced: true},
			{Key: BufferThreshold, Title: "Update size", About: "New characters required before the next streaming update.",
				Default: 24, Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: Cursor, Title: "Cursor", About: "Cursor shown at the end of a streamed reply.", Default: " ▉",
				Empty: true, Advanced: true},
			{Key: FreshFinal, Title: "Repost after", About: "Repost completed replies as new messages if they took longer than this.",
				Help: "New messages can trigger notifications that edits do not.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(0), Advanced: true},
		},
	}, {
		Key:    FilesKey,
		Parent: Key,
		Into:   Key,
		Title:  "Outgoing files",
		About:  "Local files available as chat attachments",
		Order:  40,
		Settings: []config.Setting{
			{Key: NamedFiles, Title: "Attach file paths", About: "Attach files referenced by absolute path in a reply.",
				Help: "Supports media, documents and archives referenced outside code. Remove the path from the text and send each unchanged file only once per chat.", Default: true},
			{Key: StrictFiles, Title: "Strict sending", About: "Restrict attachments to media caches and allowed folders.",
				Help:    "Recently changed files are also allowed when trusted. Sandbox files and credential folders are excluded.",
				Default: false, Advanced: true},
			{Key: RecentFiles, Title: "Trust new files", About: "Allow recently changed files when strict sending is enabled.",
				Default: true, Advanced: true},
			{Key: RecentWindow, Title: "New file window", About: "Maximum age of a file change to qualify as recent.",
				Default: 10 * time.Minute, Min: config.Bound(0), Advanced: true},
			{Key: SendableFolders, Title: "Allowed folders", About: "Additional attachment folders, with or without strict sending.",
				Help:    "Allows listed folders within system directories. Credential folders remain excluded.",
				Default: []string{}, Split: config.SplitLines, Entry: &config.Entry{Noun: "folder"}, Advanced: true},
		},
	}, everyApp()})
	registerLifecycle(cfg)
}

// everyApp returns the shared default display section. Values set here apply to any app without its own override,
// overriding tier defaults (see Shown). Env vars and slash commands are declared on each app section instead.
func everyApp() config.Section {
	settings := display(EveryName, Has{})
	for i := range settings {
		settings[i].Env, settings[i].Slash = nil, ""
		switch settings[i].Key {
		case Every(LeafStreaming):
			settings[i].About = "Stream replies where streaming is enabled."
		case Every(LeafStill):
			settings[i].About = "Custom progress reminder phrases."
			settings[i].Help = "Choose randomly without repeating the last five. Applies to phrase-only reminders. Apps can override these phrases."
		}
	}
	return config.Section{
		Key:      EveryKey,
		Parent:   Key,
		Into:     Key,
		Title:    "App defaults",
		About:    "Default display settings for chat apps",
		Order:    15,
		Settings: settings,
	}
}

// Has describes optional features and display defaults supported by a chat app.
type Has struct {
	// Reactions enables progress emoji reactions on incoming messages.
	Reactions bool
	// ReactionsOn enables progress reactions by default.
	ReactionsOn bool
	// Silent enables choosing between all alerts and important-only alerts.
	Silent bool
	// Threads enables automatic reply threads in group chats.
	Threads bool
	// Off marks apps that require no credentials to connect and stay disabled until enabled by the user.
	// Apps with Off=false are enabled by default and connect once required settings are configured.
	Off bool
	// Quotes enables quoting incoming messages in replies.
	Quotes bool
	// Private enables recipient-only notice delivery in group chats.
	Private bool
	// Tasks enables interactive task cards for tool calls.
	Tasks bool
	// Tier sets the default display tier (defaults to TierHigh when empty).
	Tier string
	// Display overrides tier defaults for specific display leaves (e.g., LeafStreaming: false).
	Display map[string]any
	// Words enables a custom thinking-status text setting when supported by the app.
	Words bool
}

// tiers defines display defaults per tier, inheriting from higher tiers and overriding specific keys.
var tiers = sync.OnceValue(func() map[string]map[string]any {
	high := map[string]any{LeafProgress: ProgressAll, LeafStreaming: true, LeafInterim: true,
		LeafLongRunning: LongOn, LeafBusyDetail: true, LeafReasoning: false}
	over := func(base, own map[string]any) map[string]any {
		out := maps.Clone(base)
		maps.Copy(out, own)
		return out
	}
	low := over(high, map[string]any{LeafProgress: ProgressOff, LeafStreaming: false, LeafInterim: false, LeafLongRunning: LongOff,
		LeafBusyDetail: false})
	return map[string]map[string]any{TierHigh: high, TierMedium: over(high, map[string]any{LeafProgress: ProgressNew}), TierLow: low,
		TierMinimal: low}
})

// displayed resolves the default value for an app display leaf: app override, then tier default, then fallback.
func displayed(has Has, leaf string, every any) any {
	if value, ok := has.Display[leaf]; ok {
		return value
	}
	if value, ok := tiers()[has.Tier][leaf]; ok {
		return value
	}
	return every
}

// Common returns the standard settings prepended to every chat app section.
// All env-backed settings are marked Private so agent commands do not inherit chat credentials or configuration.
func Common(name, title string, has Has) []config.Setting {
	env := Env(name)
	help := title + " connects as soon as required settings are filled in. Disable to disconnect and keep these settings."
	if has.Off {
		help = "No further setup is needed. Enable to start."
	}
	settings := []config.Setting{
		{Key: Enabled(name), Title: "Connect", About: "Connect " + title + " while icebath runs.", Help: help, Default: !has.Off,
			Env: []string{env + "_ENABLED"}},
		{Key: Home(name), Title: "Home chat", About: "Default chat for deliveries to " + title + ".",
			Help:    "Scheduled jobs and webhooks use this chat when no destination is specified. Use /sethome in a chat to select it.",
			Default: "", Empty: true, Env: []string{env + "_HOME_CHANNEL"}, Picks: PickChatOf(name)},
		{Key: JobThread(name), Title: "Job thread", About: "Thread or topic of the home chat that job results go to.",
			Help:    "Used when a job is delivered to the home chat. A destination naming its own thread overrides it.",
			Default: "", Empty: true, Advanced: true},
		{Key: JobSurface(name), Title: "Job result place", About: "Where a job result that a reply can continue is posted.",
			Help: "Applies when job results are mirrored. Chats without threads post it in the chat itself.", Default: SurfaceThread,
			Advanced: true, Options: config.Options(
				config.Option{Value: SurfaceThread, Title: "Own thread", About: "Open a thread for the result and continue there"},
				config.Option{Value: SurfaceChannel, Title: "In the chat", About: "Post in the chat and continue in a session for that result"},
			)},
		{Key: FreshThread(name), Title: "Fresh thread per run", About: "Open a new thread for each run of a job made in a thread.",
			Help: "When off, results of a job created in a thread or topic go back to that thread.", Default: false, Advanced: true},
		{Key: HomeTipped(name), Title: "Home tip shown", About: "Whether a chat was already told how to set a home chat.",
			Default: false, Internal: true},
		{Key: RestartNotice(name), Title: "Restart notice", About: "Tell the home chat when icebath is back after a restart.",
			Help:    "Sent once per home chat after a planned restart, as soon as " + title + " is connected again.",
			Default: true, Env: []string{env + "_RESTART_NOTIFICATION"}, Advanced: true},
	}
	if has.Reactions {
		settings = append(settings, config.Setting{Key: Reactions(name), Title: "Reactions",
			About: "React to messages to show progress.",
			Help:  "Use eyes while replying, then a check mark when finished.", Default: has.ReactionsOn, Env: []string{env + "_REACTIONS"}})
	}
	if has.Silent {
		settings = append(settings, config.Setting{Key: Notifications(name), Title: "Alerts",
			About: "Messages that trigger notification sounds.", Default: NotifyAll, Env: []string{env + "_NOTIFICATIONS"},
			Options: config.Options(
				config.Option{Value: NotifyAll, Title: "All", About: "Every message makes a sound"},
				config.Option{Value: NotifyImportant, Title: "Important", About: "Final answers and requests for input"},
			)})
	}
	if has.Quotes {
		settings = append(settings, config.Setting{Key: ReplyMode(name), Title: "Quoting",
			About: "Which parts of a reply quote your original message.", Default: QuoteFirst,
			Env: []string{env + "_REPLY_TO_MODE"}, Advanced: true, Options: config.Options(
				config.Option{Value: QuoteFirst, Title: "First", About: "Quote your message in the first part"},
				config.Option{Value: QuoteAll, Title: "All", About: "Quote your message in every part"},
				config.Option{Value: QuoteOff, Title: "None", About: "Do not quote your message"},
			)})
	}
	if has.Threads {
		settings = append(settings,
			config.Setting{Key: AutoThread(name), Title: "Threads", About: "Start a reply thread under the first message.",
				Help:    "Keep group conversations in separate threads. Direct messages are answered in place.",
				Default: true, Env: []string{env + "_AUTO_THREAD"}},
			config.Setting{Key: NoThread(name), Title: "Threadless chats", About: "Chats where replies are posted without threads.",
				Help: "Enter chat IDs or names.", Default: []string{}, Entry: &config.Entry{Noun: "chat"},
				Split: config.SplitCommas, Env: []string{env + "_NO_THREAD_CHANNELS"}})
	}
	if has.Private {
		settings = append(settings, config.Setting{Key: NoticeDelivery(name), Title: "Notices",
			About:   "Who can see system notices in group chats.",
			Help:    "Includes command results and reply errors. Direct messages are unaffected.",
			Default: NoticePublic, Env: []string{env + "_NOTICE_DELIVERY"}, Options: config.Options(
				config.Option{Value: NoticePublic, Title: "Everyone", About: "Everyone in the chat sees each notice"},
				config.Option{Value: NoticePrivate, Title: "Recipient only", About: "Show each notice only to the recipient"},
			)})
	}
	if has.Tasks {
		settings = append(settings, config.Setting{Key: TaskCards(name), Title: "Task cards",
			About:   "Display tool calls as tasks on a progress card.",
			Help:    "Tasks show running, completed or failed status. Updates stop when the reply ends.",
			Default: false, Env: []string{env + "_TASK_CARDS"}})
	}
	settings = append(settings, display(name, has)...)
	// Mark all env-backed settings Private so agent commands do not inherit them.
	for i := range settings {
		if len(settings[i].Env) > 0 {
			settings[i].Private = true
		}
	}
	return settings
}

// Private marks all env-backed settings in settings as Private except those using a variable in open
// (such as shared CLI/project env vars like GOOGLE_CLOUD_PROJECT).
func Private(settings []config.Setting, open ...string) []config.Setting {
	for i := range settings {
		opened := slices.ContainsFunc(settings[i].Env, func(variable string) bool { return slices.Contains(open, variable) })
		if len(settings[i].Env) > 0 && !opened {
			settings[i].Private = true
		}
	}
	return settings
}

// display returns the display settings for the named app, falling back from app override to tier default to shared default.
func display(name string, has Has) []config.Setting {
	env := Env(name)
	variable := func(leaf string) []string {
		return []string{env + "_" + strings.ToUpper(leaf)}
	}
	settings := []config.Setting{
		{Key: Progress(name), Title: "Tool progress", About: "Tool call details shown in chat.",
			Help: "Where supported, progress updates a single message. Log saves tool_calls.log in the profile's logs folder.", Default: displayed(has, LeafProgress, ProgressAll),
			Env: variable(LeafProgress), Slash: "verbose", Apply: config.NextMessage, Options: config.Options(
				config.Option{Value: ProgressOff, Title: "Off"},
				config.Option{Value: ProgressNew, Title: "New", About: "Show a line when the tool changes"},
				config.Option{Value: ProgressAll, Title: "All", About: "A line for each tool call"},
				config.Option{Value: ProgressVerbose, Title: "Verbose", About: "Include each tool call's arguments"},
				config.Option{Value: ProgressLog, Title: "Log", About: "Save calls to a log without posting them in chat"},
			)},
		{Key: ProgressGrouping(name), Title: "Progress grouping",
			About:   "Group tool progress in one message or post separate messages.",
			Default: displayed(has, LeafGrouping, ProgressTogether), Env: variable(LeafGrouping), Advanced: true, Apply: config.NextMessage,
			Options: config.Options(
				config.Option{Value: ProgressTogether, Title: "Together", About: "Each call adds a line to one message"},
				config.Option{Value: ProgressApart, Title: "Separate", About: "A message for each call"},
			)},
		{Key: ProgressCleanup(name), Title: "Remove progress", About: "Delete progress messages after the final reply.",
			Help:    "Requires message deletion support. Keep progress messages after failures.",
			Default: displayed(has, LeafCleanup, false), Env: variable(LeafCleanup), Advanced: true},
		{Key: Display(name, LeafStreaming), Title: "Live replies",
			About:   "Stream replies in this app when streaming is enabled.",
			Default: displayed(has, LeafStreaming, true), Env: variable(LeafStreaming), Apply: config.NextMessage},
		{Key: Display(name, LeafInterim), Title: "Progress messages",
			About:   "Show the agent's progress messages before the final answer.",
			Help:    "When disabled, show only the final answer. Already streamed text may still be visible.",
			Default: displayed(has, LeafInterim, true), Env: variable(LeafInterim), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafLongRunning), Title: "Progress reminders",
			About:   "Send periodic reminders during long replies.",
			Help:    "Frequency is set by Reminder interval in Chat apps.",
			Default: displayed(has, LeafLongRunning, LongOn), Env: variable(LeafLongRunning), Advanced: true, Apply: config.NextMessage,
			Options: config.Options(
				config.Option{Value: LongOn, Title: "Detailed", About: "Show elapsed time and current activity"},
				config.Option{Value: LongGeneric, Title: "Simple", About: "Show a reminder phrase without activity details"},
				config.Option{Value: LongOff, Title: "Off"},
			)},
		{Key: Display(name, LeafBusyDetail), Title: "Receipt details",
			About:   "Include current activity in busy-message receipts.",
			Help:    "Also controls activity details in progress reminders.",
			Default: displayed(has, LeafBusyDetail, true), Env: variable(LeafBusyDetail), Advanced: true},
		{Key: Display(name, LeafSteerAck), Title: "Steering receipt",
			About:   "Acknowledge messages queued for the agent's next step.",
			Default: displayed(has, LeafSteerAck, true), Env: variable(LeafSteerAck), Advanced: true},
		{Key: Display(name, LeafReasoning), Title: "Show reasoning", About: "Show model reasoning above the final answer.",
			Help:    "Show the first 15 lines when posting a completed answer.",
			Default: displayed(has, LeafReasoning, false), Env: variable(LeafReasoning), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafReasoningStyle), Title: "Reasoning format", About: "Format for reasoning above the answer.",
			Default: displayed(has, LeafReasoningStyle, ReasoningCode), Env: variable(LeafReasoningStyle), Advanced: true,
			Options: config.Options(
				config.Option{Value: ReasoningCode, Title: "Code block"},
				config.Option{Value: ReasoningQuote, Title: "Quote"},
				config.Option{Value: ReasoningSubtext, Title: "Small type", About: "Use Discord's -# small-text format"},
			)},
		{Key: Display(name, LeafThinking), Title: "Reasoning progress", About: "Include reasoning in tool progress updates.",
			Default: displayed(has, LeafThinking, false), Env: variable(LeafThinking), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafFriendly), Title: "Plain tool names",
			About:   "Use readable tool titles in progress updates.",
			Help:    "When disabled, show tool identifiers and omit status line text.",
			Default: displayed(has, LeafFriendly, true), Env: variable(LeafFriendly), Advanced: true},
		{Key: Display(name, LeafLiveStatus), Title: "Status line",
			About:   "Activity details shown in the app's status line, when supported.",
			Default: displayed(has, LeafLiveStatus, StatusFull), Env: variable(LeafLiveStatus), Advanced: true, Options: config.Options(
				config.Option{Value: StatusFull, Title: "Full", About: "Active tool and what it works on"},
				config.Option{Value: StatusVerb, Title: "Tool", About: "Active tool only"},
				config.Option{Value: StatusOff, Title: "Off"},
			)},
		{Key: Display(name, LeafQuietWarnings), Title: "Hide warnings", About: "Keep the agent's warnings out of the chat.",
			Default: displayed(has, LeafQuietWarnings, false), Env: variable(LeafQuietWarnings), Advanced: true},
		{Key: Display(name, LeafFooter), Title: "Reply footer",
			About:   "Show the model and context usage below each answer.",
			Default: displayed(has, LeafFooter, false), Env: variable(LeafFooter), Slash: "footer", Apply: config.NextMessage},
		{Key: Display(name, LeafFooterFields), Title: "Footer details", About: "Ordered fields shown in the reply footer.",
			Default: displayed(has, LeafFooterFields, []string{FooterModel, FooterContext, FooterFolder}), Ordered: true,
			Advanced: true, Options: config.Options(
				config.Option{Value: FooterModel, Title: "Model"},
				config.Option{Value: FooterServed, Title: "Served by", About: "Actual model used if different from the requested model"},
				config.Option{Value: FooterContext, Title: "Context used", About: "Share of model context used by the session"},
				config.Option{Value: FooterLatency, Title: "Time taken"},
				config.Option{Value: FooterFolder, Title: "Folder", About: "The folder the session works in"},
			)},
		{Key: Display(name, LeafSummary), Title: "Reply summary", About: "Summarize actions and elapsed time after each reply.",
			Help:    "Includes edits, commands, reads, searches, time, tokens and cost.",
			Default: displayed(has, LeafSummary, false), Env: variable(LeafSummary), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafTyping), Title: "Typing indicator", About: "Show a typing indicator while the agent works.",
			Help:    "Requires typing indicator support.",
			Default: displayed(has, LeafTyping, true), Env: variable(LeafTyping), Advanced: true},
		{Key: Display(name, LeafStill), Title: "Reminder phrases", About: "Custom progress reminder phrases for this app.",
			Help: "Override the default phrases for all apps.", Default: []string{}, Empty: name == EveryName,
			Split: config.SplitLines, Entry: &config.Entry{Noun: "phrase"}, Advanced: true},
	}
	// Per-app settings inherit from the shared display defaults while unset.
	if name != EveryName {
		for i := range settings {
			settings[i].Follows = Every(strings.TrimPrefix(settings[i].Key, Platform(name)+"."))
		}
	}
	if has.Words {
		settings = append(settings, config.Setting{Key: Display(name, LeafTypingText), Title: "Thinking status",
			About:   "Custom text shown while the agent thinks, when supported.",
			Default: displayed(has, LeafTypingText, ""), Empty: true, Env: variable(LeafTypingText), Advanced: true})
	}
	return settings
}
