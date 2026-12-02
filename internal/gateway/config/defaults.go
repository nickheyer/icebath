package config

import (
	"maps"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Chat apps",
		About: "Apps where people write to the agent",
		Group: config.GroupSessions,
		Order: 50,
		Settings: []config.Setting{
			{Key: ConnectTimeout, Title: "Connect", About: "How long a chat app gets to connect before the try counts as failed.",
				Help: "An app that fails is tried again, each wait longer than the one before.", Default: 30 * time.Second,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: DisconnectTimeout, Title: "Disconnect", About: "How long a chat app gets to sign off as icebath stops.",
				Default: 10 * time.Second, Zero: "No wait", Advanced: true},
			{Key: MaxInbound, Title: "Largest file", About: "The largest file taken from a message that a person sends.",
				Help:    "A bigger file is left out, and the agent is told that it was. The files of one message may be as much together.",
				Default: 128 << 20, Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
			{Key: ProgressCommand, Title: "Progress command",
				About:   "Let /verbose in a chat change how much of the tools at work shows there.",
				Help:    "Each /verbose goes on to the next of off, new, all, verbose and log, for the chat app it was typed in.",
				Default: false, Advanced: true},
			{Key: ProgressTipped, Title: "Progress tip told", About: "The tip that /verbose shows less was told in a chat already.",
				Default: false, Internal: true},
			{Key: BusyAck, Title: "Busy answers", About: "Answer a message sent while the agent works with what becomes of it.",
				Help:    "Queued, read at the next step or stopping the reply. Each chat app says whether it adds what the agent is doing.",
				Default: true, Advanced: true},
			{Key: NotifyInterval, Title: "Still working notice", About: "How often a chat is told that a long reply still runs.",
				Help: "Each chat app says whether its chats get the notice and what it says.", Default: 3 * time.Minute, Zero: "Never",
				Min: config.Bound(0), Advanced: true},
			{Key: BusyTipped, Title: "Busy tip told", About: "The tip that comes with a busy answer was told in a chat already.",
				Default: false, Internal: true},
			{Key: NoticeLife, Title: "Notice lifetime", About: "How long a short notice, such as what a command did, stays in a chat.",
				Help: "Then it is taken back, on a chat app that takes messages back.", Default: time.Duration(0), Zero: "Kept",
				Min: config.Bound(0), Advanced: true},
			{Key: StillOnly, Title: "Only your words", About: "Say only your own phrases in that notice, none of the built-in ones.",
				Default: false, Advanced: true},
			{Key: ReactionsHeard, Title: "Reactions to replies", About: "Tell the agent of a reaction a person puts on a reply, with the next reply.",
				Help: "Such as a thumbs up or down, on a chat app that reports reactions. It starts no reply itself.", Default: false},
		},
	}, {
		Key:    SessionsKey,
		Parent: Key,
		Into:   Key,
		Title:  "Chat sessions",
		About:  "Which session each chat of a chat app talks to",
		Order:  20,
		Settings: []config.Setting{
			{Key: GroupPerUser, Title: "Session per person", About: "In chats of several people, keep a session for each person who writes.",
				Help: "Turned off, everyone in a chat talks to the same session.", Default: true},
			{Key: ThreadPerUser, Title: "Per person in threads", About: "Keep a session for each person inside a thread or a topic too.",
				Help: "Turned off, a thread is one session that everyone in the thread shares.", Default: false, Advanced: true},
			{Key: ResetWords, Title: "Fresh start words", About: "Messages that start a chat over in a new session.",
				Help:    "A message that is exactly one of these, in any case, starts over. What was said before stays in your sessions.",
				Default: []string{"/new", "/reset"}, Entry: &config.Entry{Noun: "word"}, Advanced: true},
			{Key: IdleReset, Title: "Fresh start after", About: "Start a chat over once nothing was written in the chat for this long.",
				Help: "The session before stays in your sessions, and /resume in the chat goes back to one.", Default: time.Duration(0),
				Zero: "Never", Min: config.Bound(0), Advanced: true},
			{Key: DailyReset, Title: "Fresh start hour", About: "The hour of the day, from 0 to 23, past which every chat starts over.",
				Help:    "A chat starts over with the first message written after that hour, when what was last said there is from before it.",
				Default: Never, Zero: "Never", ZeroValue: Never, Counts: config.Plain, Least: config.Num(0), Most: config.Num(23),
				Advanced: true},
			{Key: ChatContext, Title: "Chat context", About: "Show the agent what else was said in a chat of several people.",
				Help:    "Messages that do not name the bot are kept for this, and shown with the next one that does. None of them is answered.",
				Default: true},
			{Key: ContextMessages, Title: "Context messages", About: "The most earlier messages that the agent is shown with one message.",
				Help: "As many are kept of each chat, the oldest giving way to the newest.", Default: 50, Counts: "messages",
				Least: config.Num(1), Most: config.Num(200), Advanced: true},
			{Key: FollowupGrace, Title: "Follow-up grace", About: "A message sent this soon after a reply starts waits for the reply.",
				Help:    "It matters where a message sent while the agent works stops the reply, so the second of two messages sent in a row does not.",
				Default: 3 * time.Second, Zero: "None", Min: config.Bound(0), Advanced: true},
			{Key: BatchDelay, Title: "Message batching", About: "Read messages one person sends in a row within this long as one.",
				Help:    "A thought sent in pieces is then answered once, rather than piece by piece.",
				Default: 600 * time.Millisecond, Unit: time.Millisecond, Zero: "Off", Min: config.Bound(0), Advanced: true},
			{Key: BatchSplitDelay, Title: "Wait after long parts", About: "How long to wait for more after a message as long as the app takes.",
				Help:    "A chat app may cut a long message in parts, which arrive a moment apart.",
				Default: 2 * time.Second, Unit: time.Millisecond, Zero: "No wait", Min: config.Bound(0), Advanced: true},
			{Key: BusyGap, Title: "Batching while busy", About: "While a reply runs, read messages sent in a row within this long as one.",
				Help:    "A burst of messages sent while the agent works then reaches it as one message.",
				Default: 350 * time.Millisecond, Unit: time.Millisecond, Zero: "No wait", Min: config.Bound(0), Advanced: true},
			{Key: BusyCap, Title: "Longest busy batch", About: "The longest a burst of messages sent while a reply runs is held.",
				Help: "Counted from the first message, however fast the next come.", Default: time.Second, Unit: time.Millisecond,
				Zero: "No bound", Min: config.Bound(0), Advanced: true},
			{Key: ProfileRoutes, Title: "Profile routes", About: "Chats that another profile answers through the accounts of this one.",
				Help:    "Each rule names a chat, a thread or a person, and the profile that answers. The rule that names the most wins.",
				Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "route", Fields: []config.Setting{
					{Key: RouteProfile, Title: "Profile", About: "The profile that answers the chats of this rule.", Default: "", Need: true},
					{Key: RouteApp, Title: "App", About: "The chat app that the rule is for, by the name of the app.", Default: "",
						Zero: "Every app"},
					{Key: RouteChat, Title: "Chat", About: "The id of the chat that the rule is for.", Default: "", Zero: "Every chat"},
					{Key: RouteThread, Title: "Thread", About: "The id of the thread or topic that the rule is for.", Default: "",
						Zero: "Every thread"},
					{Key: RouteUser, Title: "Person", About: "The id of the person that the rule is for.", Default: "", Zero: "Everyone"},
				}}},
		},
	}, {
		Key:    CleanupKey,
		Parent: Key,
		Into:   Key,
		Title:  "Long chats",
		About:  "How a chat grown too long is shortened before a reply",
		Order:  25,
		Settings: []config.Setting{
			{Key: CleanupLimit, Title: "Message limit", About: "The number of messages at which the older ones of a chat are summarized.",
				Help: "A chat that nearly fills what the model can read is shortened sooner. Where that failed, a reply is sent the newest " +
					"messages alone, up to this many.",
				Default: 5000, Counts: "messages", Least: config.Num(1), Advanced: true},
			{Key: CleanupHold, Title: "Longest wait", About: "The longest a new message waits while the chat is being shortened.",
				Help:    "After that the reply starts on the chat as it stands, and the summary takes the place of the older messages once it is done.",
				Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupIdle, Title: "Stall limit", About: "How long the summary of a long chat may stay silent before it is given up.",
				Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupCeiling, Title: "Time limit", About: "How long the summary of a long chat may take in all.",
				Help: "Never less than the stall limit.", Default: 10 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: CleanupCooldown, Title: "Wait after a failure", About: "How long a chat waits after a failed summary before the next one is tried.",
				Help:    "Each failure in a row makes the wait three times as long, up to nine times and never more than an hour.",
				Default: 5 * time.Minute, Zero: "No wait", Min: config.Bound(0), Advanced: true},
		},
	}, {
		Key:    StreamingKey,
		Parent: Key,
		Into:   Key,
		Title:  "Live replies",
		About:  "How a chat sees a reply while the agent writes",
		Order:  30,
		Settings: []config.Setting{
			{Key: Streaming, Title: "Show replies live", About: "Show a reply in the chat as the agent writes, in a message that grows.",
				Help:    "Turned off, each reply is posted once the agent finished writing. Each chat app also says whether its chats do.",
				Default: true},
			{Key: StreamingTransport, Title: "Method", About: "How a reply that is still being written is shown.", Default: TransportAuto,
				Advanced: true, Options: config.Options(
					config.Option{Value: TransportAuto, Title: "Automatic", About: "A draft where the app has drafts, else a growing message"},
					config.Option{Value: TransportEdit, Title: "Growing message", About: "A message that is changed as the reply grows"},
					config.Option{Value: TransportDraft, Title: "Draft", About: "A draft of the app, and nothing where an app has none"},
					config.Option{Value: TransportOff, Title: "Off", About: "Nothing until the reply is whole"},
				)},
			{Key: EditInterval, Title: "Update gap", About: "The least time between two updates of a reply that shows live.",
				Help: "Chat apps slow down accounts that change messages too often.", Default: time.Second, Unit: time.Millisecond,
				Min: config.Bound(200 * time.Millisecond), Advanced: true},
			{Key: BufferThreshold, Title: "Update size", About: "How many characters a reply grows by before the chat sees the next update.",
				Default: 40, Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: Cursor, Title: "Cursor", About: "The mark at the end of a reply that is still being written.", Default: " ▉",
				Zero: "None", Advanced: true},
			{Key: FreshFinal, Title: "Fresh final reply", About: "Post a reply that took longer than this as a new message once it ended.",
				Help: "A new message makes a sound on your phone, which a change of a message does not.", Default: time.Duration(0),
				Zero: "Never", Min: config.Bound(0), Advanced: true},
		},
	}, {
		Key:    FilesKey,
		Parent: Key,
		Into:   Key,
		Title:  "Files sent",
		About:  "Which files of this computer a chat may be sent",
		Order:  40,
		Settings: []config.Setting{
			{Key: NamedFiles, Title: "Named files", About: "Send the files an answer names by whole path, as attachments.",
				Help: "Images, sound, video, documents and archives named outside code. The path leaves the text, and a file the chat " +
					"has, unchanged, goes once.", Default: true},
			{Key: StrictFiles, Title: "Strict sending", About: "Send only files of the media caches and of the sendable folders.",
				Help:    "A new file goes too where new files are trusted. Nothing is read out of a sandbox, and folders of keys never go.",
				Default: false, Advanced: true},
			{Key: RecentFiles, Title: "Trust new files", About: "With strict sending, also send a file changed within the window.",
				Default: true, Advanced: true},
			{Key: RecentWindow, Title: "New file window", About: "How lately a file must have changed for strict sending to trust it.",
				Default: 10 * time.Minute, Zero: "Never", Min: config.Bound(0), Advanced: true},
			{Key: SendableFolders, Title: "Sendable folders", About: "More folders whose files a chat may be sent, strict or not.",
				Help:    "One inside a folder of the system is sent from too, but never a folder of keys inside one of them.",
				Default: []string{}, Entry: &config.Entry{Noun: "folder"}, Advanced: true},
		},
	}, everyApp()})
}

// Section of how every chat app shows the work on a reply: the settings each app's section has, but for the words an app shows while the
// agent thinks, which only some apps have. A value given here holds for each app given none of its own, over the defaults of the app
// (Shown); the section has no variables and no commands, those being each app's
func everyApp() config.Section {
	settings := display(EveryName, Has{})
	for i := range settings {
		settings[i].Env, settings[i].Slash = nil, ""
		switch settings[i].Key {
		case Every(LeafStreaming):
			settings[i].About = "Show a reply as the agent writes it, where replies show live at all."
		case Every(LeafStill):
			settings[i].About = "Your own phrases for the notice that a long reply still runs."
			settings[i].Help = "One at random, none of the last five again, where a chat app says a phrase alone. Each app may take others."
			settings[i].Zero = "The built-in ones"
		}
	}
	return config.Section{
		Key:      EveryKey,
		Parent:   Key,
		Into:     Key,
		Title:    "Every chat app",
		About:    "Shown in every chat app not set another way",
		Order:    15,
		Settings: settings,
	}
}

// What of the settings chat apps share an app can do
type Has struct {
	// Messages there can be marked with an emoji
	Reactions bool
	// The marks of Reactions are set unless the person turns them off, as the app's people are used to
	ReactionsOn bool
	// A message there can be posted without a sound
	Silent bool
	// Threads can be started under a message of a chat of several people
	Threads bool
	// The app needs nothing set to connect, as turning it on is what sets it up or starts it, so it stays off until the person turns it
	// on: an account linked by a code they scan, or a server other programs reach
	Off bool
	// A message there can quote the message it answers
	Quotes bool
	// A message of a chat of several people can be shown to one person there alone, such as an ephemeral message
	Private bool
	// The tools a reply runs can show as a card of tasks, each marked as it ends
	Tasks bool
	// Tier of the defaults of how the app's chats show the work on a reply, one of the Tier values; none takes the defaults every app has,
	// which are those of TierHigh but for the built-in preview length
	Tier string
	// The app's own defaults of those settings over its tier's, each by the leaf of its key, such as LeafStreaming: false
	Display map[string]any
	// The app shows words while the agent thinks, such as the status of a thread of Slack, so the words are a setting of the app's, whose
	// own default Display gives under LeafTypingText
	Words bool
}

// Defaults of the settings of how the chats of an app show the work on a reply that a tier sets, each by the leaf of its key: a tier
// below another takes what that one sets but for what it sets itself
var tiers = func() map[string]map[string]any {
	high := map[string]any{LeafProgress: ProgressAll, LeafPreview: PreviewBuiltIn, LeafStreaming: true, LeafInterim: true,
		LeafLongRunning: LongOn, LeafBusyDetail: true, LeafReasoning: false}
	over := func(base, own map[string]any) map[string]any {
		out := maps.Clone(base)
		maps.Copy(out, own)
		return out
	}
	low := over(high, map[string]any{LeafProgress: ProgressOff, LeafStreaming: false, LeafInterim: false, LeafLongRunning: LongOff,
		LeafBusyDetail: false})
	return map[string]map[string]any{TierHigh: high, TierMedium: over(high, map[string]any{LeafProgress: ProgressNew}), TierLow: low,
		TierMinimal: over(low, map[string]any{LeafPreview: 0})}
}()

// Default of the setting of the leaf for an app that has what has says: the app's own, else its tier's, else the one every app has
func displayed(has Has, leaf string, every any) any {
	if value, ok := has.Display[leaf]; ok {
		return value
	}
	if value, ok := tiers[has.Tier][leaf]; ok {
		return value
	}
	return every
}

// Settings every chat app's section starts with: whether the profile connects it and the chat results go to, then what the app can do of
// what the apps share. The first variable of each is the app's own, such as TELEGRAM_HOME_CHANNEL
func Common(name, title string, has Has) []config.Setting {
	env := Env(name)
	help := "Turn it off to keep what you set up here without " + title + " being answered."
	if has.Off {
		help = "It needs nothing else to start, so it stays off until you turn it on."
	}
	settings := []config.Setting{
		{Key: Enabled(name), Title: "Connect", About: "Connect " + title + " while icebath runs.", Help: help, Default: !has.Off,
			Env: []string{env + "_ENABLED"}},
		{Key: Home(name), Title: "Home chat", About: "The chat that results go to when a delivery names " + title + " alone.",
			Help: "Scheduled jobs and webhooks that deliver to " + title + " without naming a chat post here. /sethome typed in a chat " +
				"makes that chat the home chat.", Default: "", Zero: "None", Env: []string{env + "_HOME_CHANNEL"}, Picks: PickChatOf(name)},
	}
	if has.Reactions {
		settings = append(settings, config.Setting{Key: Reactions(name), Title: "Reactions",
			About: "Mark a message with an emoji while the agent works on it.",
			Help:  "Eyes while the reply is written, then a check mark once it is done.", Default: has.ReactionsOn, Env: []string{env + "_REACTIONS"}})
	}
	if has.Silent {
		settings = append(settings, config.Setting{Key: Notifications(name), Title: "Alerts",
			About: "Which messages make a sound on your phone.", Default: NotifyAll, Env: []string{env + "_NOTIFICATIONS"},
			Options: config.Options(
				config.Option{Value: NotifyAll, Title: "All", About: "Every message makes a sound"},
				config.Option{Value: NotifyImportant, Title: "Important", About: "Only answers and what waits on you"},
			)})
	}
	if has.Quotes {
		settings = append(settings, config.Setting{Key: ReplyMode(name), Title: "Quoting",
			About: "Which messages of a reply posted in parts point back at your message.", Default: QuoteFirst,
			Env: []string{env + "_REPLY_TO_MODE"}, Advanced: true, Options: config.Options(
				config.Option{Value: QuoteFirst, Title: "The first", About: "The first message of a reply quotes yours"},
				config.Option{Value: QuoteAll, Title: "Every message", About: "Each message of a reply quotes yours"},
				config.Option{Value: QuoteOff, Title: "None", About: "No message of a reply quotes yours"},
			)})
	}
	if has.Threads {
		settings = append(settings,
			config.Setting{Key: AutoThread(name), Title: "Threads", About: "Answer in a thread started under the message that begins a talk.",
				Help:    "Each talk in a chat of several people then keeps to a thread of its own. Direct chats are answered in place.",
				Default: true, Env: []string{env + "_AUTO_THREAD"}},
			config.Setting{Key: NoThread(name), Title: "Threadless chats", About: "Chats that are answered in place, never in a thread.",
				Help: "Each is the id or the name of a chat.", Default: []string{}, Entry: &config.Entry{Noun: "chat"},
				Env: []string{env + "_NO_THREAD_CHANNELS"}})
	}
	if has.Private {
		settings = append(settings, config.Setting{Key: NoticeDelivery(name), Title: "Notices",
			About:   "Who sees what icebath tells beside a reply in a chat of several people.",
			Help:    "Notices are such things as what a command did or why a reply failed. A direct chat sees them as usual.",
			Default: NoticePublic, Env: []string{env + "_NOTICE_DELIVERY"}, Options: config.Options(
				config.Option{Value: NoticePublic, Title: "Everyone", About: "Everyone in the chat sees each notice"},
				config.Option{Value: NoticePrivate, Title: "The one concerned", About: "Only the person a notice is about sees it"},
			)})
	}
	if has.Tasks {
		settings = append(settings, config.Setting{Key: TaskCards(name), Title: "Task cards",
			About:   "Show the tools the agent runs for a reply as a card of tasks.",
			Help:    "Each task shows whether the tool still runs, is done or failed. The card settles once the reply ends.",
			Default: false, Env: []string{env + "_TASK_CARDS"}})
	}
	return append(settings, display(name, has)...)
}

// Settings of how the chats of the app of the name show the work on a reply, each defaulting to what the app's own defaults and its tier
// say, else to what every app has
func display(name string, has Has) []config.Setting {
	env := Env(name)
	variable := func(leaf string) []string {
		return []string{env + "_" + strings.ToUpper(leaf)}
	}
	settings := []config.Setting{
		{Key: Progress(name), Title: "Tool progress", About: "What a chat is shown of the tools the agent runs for a reply.",
			Help: "The lines build up in one message that changes as the agent works, on an app that can change a message. " +
				"Log writes tool_calls.log in the logs folder of the profile.", Default: displayed(has, LeafProgress, ProgressAll),
			Env: variable(LeafProgress), Slash: "verbose", Apply: config.NextMessage, Options: config.Options(
				config.Option{Value: ProgressOff, Title: "Off", About: "Nothing of the tools shows"},
				config.Option{Value: ProgressNew, Title: "New tools", About: "A line each time the agent goes on to another tool"},
				config.Option{Value: ProgressAll, Title: "Every call", About: "A line for each tool call"},
				config.Option{Value: ProgressVerbose, Title: "With arguments", About: "Each call with what the agent called the tool with"},
				config.Option{Value: ProgressLog, Title: "Log file", About: "Nothing in the chat, each call written to a log file"},
			)},
		{Key: ProgressGrouping(name), Title: "Progress grouping",
			About:   "Whether the lines of tool progress build up in one message or each goes alone.",
			Default: displayed(has, LeafGrouping, ProgressTogether), Env: variable(LeafGrouping), Advanced: true, Apply: config.NextMessage,
			Options: config.Options(
				config.Option{Value: ProgressTogether, Title: "Together", About: "Each call adds a line to one message"},
				config.Option{Value: ProgressApart, Title: "Apart", About: "A message for each call"},
			)},
		{Key: ProgressCleanup(name), Title: "Clean up progress", About: "Take the messages of tool progress away once the reply is in.",
			Help:    "Only on an app that takes messages back, and never after a reply that failed.",
			Default: displayed(has, LeafCleanup, false), Env: variable(LeafCleanup), Advanced: true},
		{Key: ProgressPreview(name), Title: "Progress preview",
			About:   "The most characters of what a tool call works on that a line of progress shows.",
			Help:    "Zero shows the built-in 40 in a line, and all a call was called with in a verbose line.",
			Default: displayed(has, LeafPreview, 0), Counts: "characters", Zero: "Built-in length", Least: config.Num(0),
			Env: variable(LeafPreview), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafStreaming), Title: "Live replies",
			About:   "Show a reply in this app as the agent writes it, where replies show live at all.",
			Default: displayed(has, LeafStreaming, true), Env: variable(LeafStreaming), Apply: config.NextMessage},
		{Key: Display(name, LeafInterim), Title: "Messages on the way",
			About:   "Show what the agent writes on the way to the answer, such as before it runs a tool.",
			Help:    "Turned off, only the answer shows, but for what a reply that shows live showed already.",
			Default: displayed(has, LeafInterim, true), Env: variable(LeafInterim), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafLongRunning), Title: "Still working notices",
			About:   "Tell the chat, every little while, that a long reply still runs.",
			Help:    "How often is the Still working notice of the chat apps.",
			Default: displayed(has, LeafLongRunning, LongOn), Env: variable(LeafLongRunning), Advanced: true, Apply: config.NextMessage,
			Options: config.Options(
				config.Option{Value: LongOn, Title: "With detail", About: "How long it ran and what the agent does now"},
				config.Option{Value: LongGeneric, Title: "A phrase", About: "Only that the work goes on"},
				config.Option{Value: LongOff, Title: "Off", About: "No notice"},
			)},
		{Key: Display(name, LeafBusyDetail), Title: "Busy answer detail",
			About:   "Say what the agent is doing when a message sent while it works is answered.",
			Help:    "Also the detail of the Still working notices.",
			Default: displayed(has, LeafBusyDetail, true), Env: variable(LeafBusyDetail), Advanced: true},
		{Key: Display(name, LeafSteerAck), Title: "Steering answer",
			About:   "Answer a message sent while the agent works that it reads at the next step.",
			Default: displayed(has, LeafSteerAck, true), Env: variable(LeafSteerAck), Advanced: true},
		{Key: Display(name, LeafReasoning), Title: "Show thinking", About: "Show what the model thought above the answer it gives.",
			Help:    "The first 15 lines of it, on an answer posted whole.",
			Default: displayed(has, LeafReasoning, false), Env: variable(LeafReasoning), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafReasoningStyle), Title: "Thinking style", About: "How the thinking of the model shows above the answer.",
			Default: displayed(has, LeafReasoningStyle, ReasoningCode), Env: variable(LeafReasoningStyle), Advanced: true,
			Options: config.Options(
				config.Option{Value: ReasoningCode, Title: "Code block", About: "In a block of code"},
				config.Option{Value: ReasoningQuote, Title: "Quote", About: "As a quote"},
				config.Option{Value: ReasoningSubtext, Title: "Small type", About: "In small type, as Discord shows a line that begins -#"},
			)},
		{Key: Display(name, LeafThinking), Title: "Thinking lines", About: "Show what the model thinks among the lines of tool progress.",
			Default: displayed(has, LeafThinking, false), Env: variable(LeafThinking), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafFriendly), Title: "Plain tool names",
			About:   "Name the tools at work by their titles in plain words rather than by their names.",
			Help:    "Turned off, the lines of tool progress give the names, and the status line says nothing.",
			Default: displayed(has, LeafFriendly, true), Env: variable(LeafFriendly), Advanced: true},
		{Key: Display(name, LeafLiveStatus), Title: "Status line",
			About:   "What the line of the app that says what the bot does says, where the app has one.",
			Default: displayed(has, LeafLiveStatus, StatusFull), Env: variable(LeafLiveStatus), Advanced: true, Options: config.Options(
				config.Option{Value: StatusFull, Title: "Tool and subject", About: "The tool at work and what it works on"},
				config.Option{Value: StatusVerb, Title: "Tool alone", About: "The tool at work"},
				config.Option{Value: StatusOff, Title: "Off", About: "Nothing"},
			)},
		{Key: Display(name, LeafQuietWarnings), Title: "Hide warnings", About: "Keep the warnings of the agent out of the chat.",
			Help:    "Such as a fallback model in use, or why a reply failed.",
			Default: displayed(has, LeafQuietWarnings, false), Env: variable(LeafQuietWarnings), Advanced: true},
		{Key: Display(name, LeafFooter), Title: "Reply footer",
			About:   "Add a line under each answer with the model and how much of the context is used.",
			Default: displayed(has, LeafFooter, false), Env: variable(LeafFooter), Slash: "footer", Apply: config.NextMessage},
		{Key: Display(name, LeafFooterFields), Title: "Footer details", About: "The details the line under each answer gives, in order.",
			Default: displayed(has, LeafFooterFields, []string{FooterModel, FooterContext, FooterFolder}), Ordered: true,
			Advanced: true, Options: config.Options(
				config.Option{Value: FooterModel, Title: "Model", About: "The model that answered"},
				config.Option{Value: FooterServed, Title: "Served by", About: "The model that served it, where not the one asked for"},
				config.Option{Value: FooterContext, Title: "Context used", About: "How much of the model's context the session uses"},
				config.Option{Value: FooterLatency, Title: "Time taken", About: "How long the reply took"},
				config.Option{Value: FooterFolder, Title: "Folder", About: "The folder the session works in"},
			)},
		{Key: Display(name, LeafSummary), Title: "Reply summary", About: "Add a line after each reply of what the agent did and how long it took.",
			Help:    "Edits, commands, reads and searches, with the time, the tokens and the cost of the reply.",
			Default: displayed(has, LeafSummary, false), Env: variable(LeafSummary), Advanced: true, Apply: config.NextMessage},
		{Key: Display(name, LeafTyping), Title: "Writing sign", About: "Show the chat that the agent writes while it works on a reply.",
			Help:    "Such as the dots of a person typing, where the app has them.",
			Default: displayed(has, LeafTyping, true), Env: variable(LeafTyping), Advanced: true},
		{Key: Display(name, LeafStill), Title: "Still working words", About: "Your own phrases for the notice that a long reply still runs here.",
			Help: "They take the place of those set for every chat app.", Default: []string{}, Zero: "As every app",
			Entry: &config.Entry{Noun: "phrase"}, Advanced: true},
	}
	if has.Words {
		settings = append(settings, config.Setting{Key: Display(name, LeafTypingText), Title: "Thinking words",
			About:   "What the app shows while the agent thinks, where it shows words of its own.",
			Default: displayed(has, LeafTypingText, ""), Zero: "The app's own", Env: variable(LeafTypingText), Advanced: true})
	}
	return settings
}
