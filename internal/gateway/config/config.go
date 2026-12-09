package config

import "strings"

// Settings of the chat apps of a profile: those every app shares sit under the key itself, those of one app under the key and its name
const (
	Key = "gateway"
	// Longest an app gets to connect before the try counts as failed
	ConnectTimeout = Key + ".connect_timeout"
	// Longest an app gets to end its connection as icebath stops
	DisconnectTimeout = Key + ".disconnect_timeout"
	// Largest file taken from a message a user sent, and the most the files of one message may be together
	MaxInbound = Key + ".max_inbound_media_bytes"
	// Connections to the chat apps use the proxy and certificate variables of the profile's environment
	TrustEnv = Key + ".trust_env"
)

// Settings of the pause before each file of a reply: the mode, and the shortest and longest pause of the custom mode
const (
	HumanDelayKey  = Key + ".human_delay"
	HumanDelayMode = HumanDelayKey + ".mode"
	HumanDelayMin  = HumanDelayKey + ".min"
	HumanDelayMax  = HumanDelayKey + ".max"
)

// Modes of the pause before each file of a reply
const (
	// No pause
	DelayOff = "off"
	// A random pause of the natural range, from 800 ms to 2.5 s
	DelayNatural = "natural"
	// A random pause between the shortest and the longest the settings give
	DelayCustom = "custom"
)

// Key of the section of a chat app's own settings, by the name sessions started on the app record as their source, such as telegram
func Platform(name string) string {
	return Key + "." + name
}

// Key of the setting that turns the app of the name on for the profile
func Enabled(name string) string {
	return Platform(name) + ".enabled"
}

// Key of the setting naming the chat of the app that results go to when a delivery names the app alone
func Home(name string) string {
	return Platform(name) + ".home_channel"
}

// Key of the setting that has the app of the name mark a message with an emoji while the agent works on it
func Reactions(name string) string {
	return Platform(name) + ".reactions"
}

// Key of the setting that says which messages of the app of the name make a sound on the user's phone
func Notifications(name string) string {
	return Platform(name) + ".notifications"
}

// Key of the setting that has the app of the name answer in a thread started under the message that begins a talk
func AutoThread(name string) string {
	return Platform(name) + ".auto_thread"
}

// Key of the setting listing the chats of the app of the name that are answered in place, never in a thread
func NoThread(name string) string {
	return Platform(name) + ".no_thread_chats"
}

// Key of the setting that says which messages of a reply posted in parts quote the message the reply answers, on the app of the name
func ReplyMode(name string) string {
	return Platform(name) + ".reply_to_mode"
}

// Which messages of a reply quote the message it answers
const (
	// The first alone, as it is when the app has no such setting
	QuoteFirst = "first"
	// Every one
	QuoteAll = "all"
	// None
	QuoteOff = "off"
)

// Key of the setting that says who sees the notices of the app of the name in a chat of several people: everyone there, or the user
// each concerns alone
func NoticeDelivery(name string) string {
	return Platform(name) + ".notice_delivery"
}

// Who sees a notice in a chat of several people
const (
	// Everyone in the chat
	NoticePublic = "public"
	// The user it concerns alone
	NoticePrivate = "private"
)

// Key of the setting that has the app of the name show the tools a reply runs as a card of tasks
func TaskCards(name string) string {
	return Platform(name) + ".task_cards"
}

// Leaves of the keys of the settings of how the chats of an app show the work on a reply, each under the app's own section: what
// Has.Display gives an app's own default of over the default of its tier
const (
	// What a chat is shown of the tools a reply runs
	LeafProgress = "tool_progress"
	// Whether those lines build up in one message or each goes alone
	LeafGrouping = "tool_progress_grouping"
	// Those messages are taken away once the reply is in
	LeafCleanup = "cleanup_progress"
	// Replies show as they are written
	LeafStreaming = "streaming"
	// What the agent writes on the way to its answer shows
	LeafInterim = "interim_assistant_messages"
	// A notice tells, every little while, that a long reply still runs
	LeafLongRunning = "long_running_notifications"
	// The answer to a message sent while the agent works says what the agent is doing
	LeafBusyDetail = "busy_ack_detail"
	// A message sent while the agent works that steers the reply is answered so
	LeafSteerAck = "busy_steer_ack_enabled"
	// The thinking of the model shows above its answer, and how
	LeafReasoning      = "show_reasoning"
	LeafReasoningStyle = "reasoning_style"
	// The thinking of the model shows among the lines of tool progress
	LeafThinking = "thinking_progress"
	// Tools are named in plain words rather than by their names
	LeafFriendly = "friendly_tool_labels"
	// What the app's line of what the bot does says
	LeafLiveStatus = "live_status"
	// Warnings of the agent are kept out of the chat
	LeafQuietWarnings = "suppress_warning_notifications"
	// A line under each answer says what answered and how much of its context is used, and which details it gives
	LeafFooter       = "runtime_footer"
	LeafFooterFields = "runtime_footer_fields"
	// A line after each reply says what its tool calls did, how long it took, its tokens and its cost
	LeafSummary = "turn_summary"
	// The chat is shown the agent writes, and the words an app that shows words then shows (Has.Words)
	LeafTyping     = "typing_indicator"
	LeafTypingText = "typing_status_text"
	// The user's own phrases for the notice that a long reply still runs, in this app over those of every app
	LeafStill = "still_phrases"
)

// Key of the setting of the leaf of the app of the name, such as Display(name, LeafStreaming)
func Display(name, leaf string) string {
	return Platform(name) + "." + leaf
}

// Tiers of the defaults of how the chats of an app show the work on a reply, by how much the app's people want to see: everything, some,
// little, or nothing but the answer
const (
	TierHigh    = "high"
	TierMedium  = "medium"
	TierLow     = "low"
	TierMinimal = "minimal"
)

// Key of the setting that says what the chats of the app of the name are shown of the tools a reply runs while it runs
func Progress(name string) string {
	return Display(name, LeafProgress)
}

// What a chat is shown of the tools a reply runs
const (
	// Nothing
	ProgressOff = "off"
	// A line each time the reply turns to another tool
	ProgressNew = "new"
	// A line for each call
	ProgressAll = "all"
	// A line for each call with what the agent called the tool with
	ProgressVerbose = "verbose"
	// Nothing in the chat: each call is written to the log of tool calls in the logs folder of the profile
	ProgressLog = "log"
)

// Key of the setting that says whether the lines of tool progress of the app of the name build up in one message or each goes in one
// of its own
func ProgressGrouping(name string) string {
	return Display(name, LeafGrouping)
}

// How the lines of tool progress go
const (
	// Together in one message, which is changed as lines come
	ProgressTogether = "accumulate"
	// Each in a message of its own
	ProgressApart = "separate"
)

// Key of the setting that has the messages of tool progress of the app of the name taken away once the reply is in
func ProgressCleanup(name string) string {
	return Display(name, LeafCleanup)
}

// Lets /verbose typed in a chat change what the chats of its app are shown of the tools a reply runs
const ProgressCommand = Key + ".tool_progress_command"

// The tip that /verbose shows less was told in a chat already, so it is never told again
const ProgressTipped = Key + ".tool_progress_tipped"

// How the notice of a long reply tells it still runs
const (
	// With how long it ran and what the agent does now
	LongOn = "on"
	// With a phrase that says the work goes on
	LongGeneric = "generic"
	// Not at all
	LongOff = "off"
)

// How the thinking of the model shows above its answer
const (
	// In a block of code
	ReasoningCode = "code"
	// Quoted
	ReasoningQuote = "blockquote"
	// In small type, as Discord shows a line that starts with -#
	ReasoningSubtext = "subtext"
)

// What the line of an app that says what the bot does says
const (
	// The tool and what it works on
	StatusFull = "full"
	// The tool alone
	StatusVerb = "verb"
	// Nothing
	StatusOff = "off"
)

// Details the line under an answer gives
const (
	// The model that answered
	FooterModel = "model"
	// The model the provider said served the answer, where it is not the one asked for
	FooterServed = "served_model"
	// How much of the model's context the session uses
	FooterContext = "context_pct"
	// How long the reply took
	FooterLatency = "latency"
	// The folder the session works in
	FooterFolder = "cwd"
)

// Answers a message sent while the agent works with what became of it, where the app's settings allow
const BusyAck = Key + ".busy_ack_enabled"

// How often a chat is told that a long reply still runs, never when zero
const NotifyInterval = Key + ".notify_interval"

// The tip the agent gives with what became of a message sent while it worked was told in a chat already, so it is never told again
const BusyTipped = Key + ".busy_tipped"

// How long a short notice of a chat, such as what a command did, stays before it is taken back, on an app that takes messages back; kept
// for good at zero
const NoticeLife = Key + ".notice_life"

// The phrases of the user's own for the notice that a long reply still runs (LeafStill) are said alone, none of icebath's with them
const StillOnly = Key + ".still_phrases_only"

// A reaction a user puts on a reply of the agent is told to the agent with its next reply
const ReactionsHeard = Key + ".reactions_heard"

// Each answer is kept as owed to its chat from before its first send until the chat app took it, so an answer that a stop, a lost
// connection or a refused send left unsent goes out again, a few times at most and never once a day passed
const DeliveryLedger = Key + ".delivery_ledger"

// Which messages make a sound
const (
	// Every message
	NotifyAll = "all"
	// The answer of a reply and what waits on the user, never what the agent writes on the way
	NotifyImportant = "important"
)

// Start of the environment variables that set an app's settings, by the name of the app: its letters in upper case
func Env(name string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

// Kind of thing the picker of chats picks, which the settings naming a chat of an app open, such as the one results are delivered to
const PickChat = "chat"

// What a setting naming a chat of the app of the name picks it with: the picker of chats, listing the chats of that app
func PickChatOf(name string) string {
	return PickChat + ":" + name
}

// Settings of which session each chat of a profile's chat apps talks to
const (
	SessionsKey = Key + ".sessions"
	// In a chat of several people each person talks to a session of their own, rather than all of them to one
	GroupPerUser = SessionsKey + ".group_per_user"
	// Inside a thread or a topic each person talks to a session of their own too, rather than the thread being one session
	ThreadPerUser = SessionsKey + ".thread_per_user"
	// Messages that start a chat over in a new session, each matched whole and in any case
	ResetWords = SessionsKey + ".reset_words"
	// A chat nothing was written in for this long starts over in a new session, never when zero
	IdleReset = SessionsKey + ".idle_reset"
	// DailyResetOn turns on the daily fresh start at the DailyReset hour.
	DailyResetOn = SessionsKey + ".daily_reset_on"
	// DailyReset is an hour from 0 to 23.
	DailyReset = SessionsKey + ".daily_reset"
	// Rules that have chats of this profile's accounts answered by another profile, the one that names the most of a message winning
	ProfileRoutes = SessionsKey + ".profile_routes"
	// A session of a chat of several people is shown what else was said there since it was last sent a message, with the next one
	ChatContext = SessionsKey + ".chat_context"
	// Most messages of it a session is shown with one message, which is also how many of each chat are kept
	ContextMessages = SessionsKey + ".chat_context_messages"
	// A message that arrives this soon after a reply began waits for the reply where it would otherwise stop it, never when zero
	FollowupGrace = SessionsKey + ".followup_grace"
	// Messages of text one person sends in a row within this long of each other are read as one, never when zero, and within the longer
	// wait after one that fills what the app takes in a message, which the app may have cut from a longer one
	BatchDelay      = SessionsKey + ".text_batch_delay"
	BatchSplitDelay = SessionsKey + ".text_batch_split_delay"
	// While a reply runs, the quiet that closes a burst of messages, and the longest a burst is held from its first message however fast
	// the next come
	BusyGap = SessionsKey + ".busy_batch_gap"
	BusyCap = SessionsKey + ".busy_batch_cap"
)

// Settings of the cleanup of a long chat before a reply: the older messages of a chat grown too long are summarized before the agent
// answers there
const (
	CleanupKey = Key + ".cleanup"
	// Messages a chat may hold before it is shortened however few tokens they take, which is also the most a reply is sent of a chat
	// that could not be shortened
	CleanupLimit = CleanupKey + ".hard_message_limit"
	// Longest a new message waits for the cleanup, after which the reply starts on the chat as it stands
	CleanupHold = CleanupKey + ".max_turn_hold_seconds"
	// Longest the cleanup may go without a word from the summary model, and longest it may take in all
	CleanupIdle    = CleanupKey + ".timeout_seconds"
	CleanupCeiling = CleanupKey + ".total_ceiling_seconds"
	// Wait after a cleanup failed before the next is tried, which failures in a row lengthen
	CleanupCooldown = CleanupKey + ".failure_cooldown_seconds"
)

// Fields of one rule that has chats answered by another profile: the app, the chat, the thread and the user it is for, any of them
// left out standing for every one, and the profile that answers
const (
	RouteApp     = "app"
	RouteChat    = "chat"
	RouteThread  = "thread"
	RouteUser    = "user"
	RouteProfile = "profile"
)

// Settings of how the chats of a profile's chat apps see a reply while it is written
const (
	StreamingKey = Key + ".streaming"
	// A reply shows in the chat as it is written, in a message that grows, rather than once it is whole, where the app's own setting,
	// LeafStreaming, lets it too
	Streaming = StreamingKey + ".enabled"
	// How a reply being written is shown: Auto, Edit, Draft or Off
	StreamingTransport = StreamingKey + ".transport"
	// Least time between two changes of the message a reply grows in
	EditInterval = StreamingKey + ".edit_interval"
	// Characters a reply grows by before the message that shows it is changed
	BufferThreshold = StreamingKey + ".buffer_threshold"
	// Mark at the end of a reply that is still being written
	Cursor = StreamingKey + ".cursor"
	// A reply that took longer than this to write is posted as a new message at its end, never when zero
	FreshFinal = StreamingKey + ".fresh_final_after"
)

// How a reply being written is shown
const (
	// As a draft where the app has drafts and the chat is one user's, otherwise in a message that is changed
	TransportAuto = "auto"
	// In a message that is changed as the reply grows
	TransportEdit = "edit"
	// As a draft of the app, nothing on apps without drafts
	TransportDraft = "draft"
	// Not at all
	TransportOff = "off"
)

// Settings of which files of this computer the chats of a profile's chat apps are sent
const (
	FilesKey = Key + ".files"
	// A file an answer names bare in its text by its whole path goes to the chat with it, the path taken out of the text
	NamedFiles = FilesKey + ".named"
	// Files go only from the media caches and the folders of SendableFolders, and a new one where RecentFiles says so
	StrictFiles = FilesKey + ".strict"
	// With strict sending on, a file changed within the window goes too, none when it is zero
	RecentFiles  = FilesKey + ".trust_recent"
	RecentWindow = FilesKey + ".recent_window"
	// Folders whose files go whether or not sending is strict, even inside a folder nothing else goes from, but for the folders of keys
	// inside them
	SendableFolders = FilesKey + ".folders"
)
