package config

import "strings"

// Shared gateway configuration keys. Per-app settings live under gateway.<app>.
const (
	Key = "gateway"
	// ConnectTimeout is the maximum time allowed for a chat app connection attempt.
	ConnectTimeout = Key + ".connect_timeout"
	// DisconnectTimeout is the maximum time allowed for a chat app to disconnect on shutdown.
	DisconnectTimeout = Key + ".disconnect_timeout"
	// MaxInbound limits the maximum size in bytes of incoming attachments per file and per message.
	MaxInbound = Key + ".max_inbound_media_bytes"
	// TrustEnv enables proxy and certificate environment variables for chat app connections.
	TrustEnv = Key + ".trust_env"
	// QuietNarration drops posts that only narrate silence (such as "*(silent)*" or a lone period) before they reach a chat, except
	// results of scheduled runs.
	QuietNarration = Key + ".filter_silence_narration"
	// JobMirror adds a scheduled job's result to the conversation of the chat it is posted in, so a reply there continues from it, for
	// results posted to the home chat or back to the chat the job came from. A job's own mirror choice takes precedence.
	JobMirror = Key + ".mirror_job_results"
	// Tips ends the notice of a session someone started with a reset word with a tip about a command that chat can run.
	Tips = Key + ".tips"
)

// Delay settings applied before sending each attachment in a reply.
const (
	HumanDelayKey  = Key + ".human_delay"
	HumanDelayMode = HumanDelayKey + ".mode"
	HumanDelayMin  = HumanDelayKey + ".min"
	HumanDelayMax  = HumanDelayKey + ".max"
)

// Attachment pacing modes.
const (
	DelayOff     = "off"
	DelayNatural = "natural" // Random delay between 800 ms and 2.5 s.
	DelayCustom  = "custom"  // Random delay between HumanDelayMin and HumanDelayMax.
)

// Platform returns the config section key for a chat app by its session source name (e.g., telegram).
func Platform(name string) string {
	return Key + "." + name
}

// Enabled returns the config key that enables or disables a chat app.
func Enabled(name string) string {
	return Platform(name) + ".enabled"
}

// Home returns the config key for an app's default destination chat.
func Home(name string) string {
	return Platform(name) + ".home_channel"
}

// JobThread returns the config key for the thread or topic in an app's home chat that scheduled results addressed to the home chat
// are posted in.
func JobThread(name string) string {
	return Platform(name) + ".job_thread"
}

// JobSurface returns the config key choosing where a scheduled result a chat may continue is posted: a thread of its own
// (SurfaceThread) or the chat itself (SurfaceChannel).
func JobSurface(name string) string {
	return Platform(name) + ".job_surface"
}

// FreshThread returns the config key that opens a new thread for each run of a job created inside a thread or topic, instead of
// posting back into that thread.
func FreshThread(name string) string {
	return Platform(name) + ".job_fresh_thread"
}

// RestartNotice returns the config key that tells an app's home chat when icebath is back online after a planned restart.
func RestartNotice(name string) string {
	return Platform(name) + ".restart_notice"
}

// HomeTipped returns the config key recording that an app's chats were told once how to set a home chat.
func HomeTipped(name string) string {
	return Platform(name) + ".home_tipped"
}

// Housekeeping and watcher settings of the chat app service.
const (
	// RouteDays is how many days a chat may stay silent before the saved link between it and a session is dropped (0 keeps every one).
	RouteDays = Key + ".route_days"
	// StallNotice is how long a running reply may make no progress before the chat is told (0 never tells).
	StallNotice = Key + ".stall_notice"
	// ReconnectAttention is how long a chat app may keep failing to reconnect before it is flagged as needing attention (0 never flags).
	ReconnectAttention = Key + ".reconnect_attention_after"
)

// Places for scheduled results a chat may continue.
const (
	SurfaceThread  = "thread"  // A thread of its own, whose conversation starts from the result.
	SurfaceChannel = "channel" // The chat itself, whose own conversation gets the result.
)

// Reactions returns the config key controlling progress emoji reactions on incoming messages.
func Reactions(name string) string {
	return Platform(name) + ".reactions"
}

// Notifications returns the config key controlling which messages trigger notification sounds.
func Notifications(name string) string {
	return Platform(name) + ".notifications"
}

// AutoThread returns the config key enabling automatic reply threads under incoming messages.
func AutoThread(name string) string {
	return Platform(name) + ".auto_thread"
}

// NoThread returns the config key listing chats where replies are posted inline without threads.
func NoThread(name string) string {
	return Platform(name) + ".no_thread_chats"
}

// ReplyMode returns the config key controlling quote behavior for multi-part replies.
func ReplyMode(name string) string {
	return Platform(name) + ".reply_to_mode"
}

// Reply quoting modes.
const (
	QuoteFirst = "first" // Quote only the first message part (default).
	QuoteAll   = "all"   // Quote every message part.
	QuoteOff   = "off"   // Never quote.
)

// NoticeDelivery returns the config key controlling group chat notice visibility.
func NoticeDelivery(name string) string {
	return Platform(name) + ".notice_delivery"
}

// Group notice visibility modes.
const (
	NoticePublic  = "public"  // Visible to everyone in the chat.
	NoticePrivate = "private" // Visible only to the recipient when supported.
)

// TaskCards returns the config key enabling interactive task cards for tool calls.
func TaskCards(name string) string {
	return Platform(name) + ".task_cards"
}

// Per-app display setting leaf keys, used under each app section and overridden via Has.Display or tier defaults.
const (
	// LeafProgress controls tool progress detail shown in chat.
	LeafProgress = "tool_progress"
	// LeafGrouping controls whether tool progress lines accumulate in one message or post separately.
	LeafGrouping = "tool_progress_grouping"
	// LeafCleanup deletes progress messages after the final reply is sent.
	LeafCleanup = "cleanup_progress"
	// LeafStreaming streams replies incrementally during generation.
	LeafStreaming = "streaming"
	// LeafInterim shows intermediate assistant text before the final reply.
	LeafInterim = "interim_assistant_messages"
	// LeafLongRunning sends periodic reminders while a long reply is still running.
	LeafLongRunning = "long_running_notifications"
	// LeafBusyDetail includes current activity details in busy acknowledgments.
	LeafBusyDetail = "busy_ack_detail"
	// LeafSteerAck acknowledges messages queued to steer an in-flight reply.
	LeafSteerAck = "busy_steer_ack_enabled"
	// LeafReasoning and LeafReasoningStyle control displaying model reasoning above the final reply.
	LeafReasoning      = "show_reasoning"
	LeafReasoningStyle = "reasoning_style"
	// LeafThinking includes reasoning snippets in tool progress updates.
	LeafThinking = "thinking_progress"
	// LeafFriendly replaces raw tool identifiers with readable titles.
	LeafFriendly = "friendly_tool_labels"
	// LeafLiveStatus controls detail shown in the app's native status line.
	LeafLiveStatus = "live_status"
	// LeafQuietWarnings suppresses agent warning notices in chat.
	LeafQuietWarnings = "suppress_warning_notifications"
	// LeafFooter and LeafFooterFields control displaying model and context usage below replies.
	LeafFooter       = "runtime_footer"
	LeafFooterFields = "runtime_footer_fields"
	// LeafSummary appends a summary of tool calls, duration, tokens, and cost after each reply.
	LeafSummary = "turn_summary"
	// LeafTyping and LeafTypingText control typing indicators and custom thinking status text.
	LeafTyping     = "typing_indicator"
	LeafTypingText = "typing_status_text"
	// LeafStill lists custom reminder phrases for long-running replies on this app.
	LeafStill = "still_phrases"
)

// Display returns the config key for a per-app display setting leaf.
func Display(name, leaf string) string {
	return Platform(name) + "." + leaf
}

// Display default tiers ordered from most verbose to quietest.
const (
	TierHigh    = "high"
	TierMedium  = "medium"
	TierLow     = "low"
	TierMinimal = "minimal"
)

// Progress returns the tool progress setting key for a chat app.
func Progress(name string) string {
	return Display(name, LeafProgress)
}

// Tool progress verbosity levels.
const (
	ProgressOff     = "off"     // No tool progress shown.
	ProgressNew     = "new"     // Post a line when switching to a different tool.
	ProgressAll     = "all"     // Post a line for every tool call.
	ProgressVerbose = "verbose" // Post a line with tool arguments for every call.
	ProgressLog     = "log"     // Write calls to tool_calls.log instead of chat.
)

// ProgressGrouping returns the tool progress grouping setting key for a chat app.
func ProgressGrouping(name string) string {
	return Display(name, LeafGrouping)
}

// Tool progress grouping modes.
const (
	ProgressTogether = "accumulate" // Update a single message with progress lines.
	ProgressApart    = "separate"   // Post a separate message per call.
)

// ProgressCleanup returns the cleanup_progress setting key for a chat app.
func ProgressCleanup(name string) string {
	return Display(name, LeafCleanup)
}

// ProgressCommand allows /verbose in chat to cycle tool progress levels for that app.
const ProgressCommand = Key + ".tool_progress_command"

// ProgressTipped records whether the /verbose hint has already been shown in chat.
const ProgressTipped = Key + ".tool_progress_tipped"

// Long-running reminder modes.
const (
	LongOn      = "on"      // Include elapsed time and current activity.
	LongGeneric = "generic" // Show a generic progress phrase only.
	LongOff     = "off"     // Disable periodic reminders.
)

// Model reasoning display styles.
const (
	ReasoningCode    = "code"       // Code block.
	ReasoningQuote   = "blockquote" // Blockquote.
	ReasoningSubtext = "subtext"    // Small subtext (e.g., Discord -# prefix).
)

// Live status line modes.
const (
	StatusFull = "full" // Active tool and target.
	StatusVerb = "verb" // Active tool only.
	StatusOff  = "off"  // Disabled.
)

// Reply footer field identifiers.
const (
	FooterModel   = "model"        // Requested model.
	FooterServed  = "served_model" // Actual served model if different from requested.
	FooterContext = "context_pct"  // Context window utilization percentage.
	FooterLatency = "latency"      // Reply elapsed duration.
	FooterFolder  = "cwd"          // Session working directory.
)

// BusyAck enables acknowledging messages received while the agent is busy.
const BusyAck = Key + ".busy_ack_enabled"

// NotifyInterval sets the interval between long-running progress reminders (0 disables).
const NotifyInterval = Key + ".notify_interval"

// BusyTipped records whether the busy-message tip has already been shown in chat.
const BusyTipped = Key + ".busy_tipped"

// NoticeLife sets how long temporary chat notices stay before deletion (0 keeps them permanently).
const NoticeLife = Key + ".notice_life"

// StillOnly uses only custom LeafStill reminder phrases without built-in phrases.
const StillOnly = Key + ".still_phrases_only"

// ReactionsHeard passes user reactions on agent replies to the next reply as context.
const ReactionsHeard = Key + ".reactions_heard"

// DeliveryLedger persists pending outbound replies so failed or interrupted sends can retry up to 3 times within 24 hours.
const DeliveryLedger = Key + ".delivery_ledger"

// Notification sound modes.
const (
	NotifyAll       = "all"       // Every message triggers a notification.
	NotifyImportant = "important" // Only final answers and user prompts notify.
)

// Env returns the uppercase environment variable prefix for a chat app name.
func Env(name string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
}

// PickChat is the picker kind identifier for selecting a chat app destination.
const PickChat = "chat"

// PickChatOf returns the picker specifier for selecting a chat on the named app.
func PickChatOf(name string) string {
	return PickChat + ":" + name
}

// Chat session routing and message batching settings.
const (
	SessionsKey = Key + ".sessions"
	// GroupPerUser gives each user a separate session in group chats.
	GroupPerUser = SessionsKey + ".group_per_user"
	// ThreadPerUser gives each user a separate session inside threads and topics.
	ThreadPerUser = SessionsKey + ".thread_per_user"
	// ResetWords are case-insensitive full-message commands that start a fresh session.
	ResetWords = SessionsKey + ".reset_words"
	// IdleReset starts a new session after this duration of inactivity (0 disables).
	IdleReset = SessionsKey + ".idle_reset"
	// DailyResetOn enables resetting sessions daily at the DailyReset hour.
	DailyResetOn = SessionsKey + ".daily_reset_on"
	// DailyReset is an hour from 0 to 23.
	DailyReset = SessionsKey + ".daily_reset"
	// ProfileRoutes routes matching chats from this profile's accounts to another profile, with the most specific rule winning.
	ProfileRoutes = SessionsKey + ".profile_routes"
	// ChatContext includes recent non-mention group messages as context on the next mention.
	ChatContext = SessionsKey + ".chat_context"
	// ContextMessages sets how many recent chat messages are retained and included as context.
	ContextMessages = SessionsKey + ".chat_context_messages"
	// FollowupGrace queues rapid follow-ups during the initial grace window instead of interrupting (0 disables).
	FollowupGrace = SessionsKey + ".followup_grace"
	// BatchDelay and BatchSplitDelay combine rapid consecutive messages and split-message bursts (0 disables).
	BatchDelay      = SessionsKey + ".text_batch_delay"
	BatchSplitDelay = SessionsKey + ".text_batch_split_delay"
	// BusyGap and BusyCap control coalescing bursts received while a reply is in progress.
	BusyGap = SessionsKey + ".busy_batch_gap"
	BusyCap = SessionsKey + ".busy_batch_cap"
	// MessageTimes opens each chat message the agent reads with the date and time it was sent; the chat history keeps the message clean.
	MessageTimes = SessionsKey + ".message_timestamps"
	// HideIDs shows the agent digests in place of the IDs of people and chats, on chat apps where it never needs the real ones.
	HideIDs = SessionsKey + ".hide_ids"
)

// Long chat summarization settings before a reply.
const (
	CleanupKey = Key + ".cleanup"
	// CleanupLimit is the hard message count cap triggering summarization or tail truncation on failure.
	CleanupLimit = CleanupKey + ".hard_message_limit"
	// CleanupHold is the maximum time an incoming message waits for summarization before replying immediately.
	CleanupHold = CleanupKey + ".max_turn_hold_seconds"
	// CleanupIdle and CleanupCeiling bound per-call inactivity and total time for summarization.
	CleanupIdle    = CleanupKey + ".timeout_seconds"
	CleanupCeiling = CleanupKey + ".total_ceiling_seconds"
	// CleanupCooldown is the base backoff delay after a failed summarization attempt.
	CleanupCooldown = CleanupKey + ".failure_cooldown_seconds"
)

// Profile route matching fields (omitted fields act as wildcards).
const (
	RouteApp     = "app"
	RouteChat    = "chat"
	RouteThread  = "thread"
	RouteUser    = "user"
	RouteProfile = "profile"
	// RouteScope matches the server, workspace, or team holding the chat, and RouteOn turns a route off without deleting it.
	RouteScope = "scope"
	RouteOn    = "on"
)

// Live reply streaming settings.
const (
	StreamingKey = Key + ".streaming"
	// Streaming enables incremental message updates when the app also enables LeafStreaming.
	Streaming = StreamingKey + ".enabled"
	// StreamingTransport selects how streamed replies are delivered: Auto, Edit, Draft, or Off.
	StreamingTransport = StreamingKey + ".transport"
	// EditInterval sets the minimum interval between streamed message edits.
	EditInterval = StreamingKey + ".edit_interval"
	// BufferThreshold sets the minimum character delta before sending the next streamed update.
	BufferThreshold = StreamingKey + ".buffer_threshold"
	// Cursor is the indicator appended to in-progress streamed replies.
	Cursor = StreamingKey + ".cursor"
	// FreshFinal reposts long replies as a new message when completed after this duration (0 disables).
	FreshFinal = StreamingKey + ".fresh_final_after"
)

// Streaming transport modes.
const (
	TransportAuto  = "auto"  // Use native drafts in direct chats when supported, or edit a posted message otherwise.
	TransportEdit  = "edit"  // Edit a posted message as text arrives.
	TransportDraft = "draft" // Use native drafts only, skipping streaming when unsupported.
	TransportOff   = "off"   // Disable streaming.
)

// Outgoing local file attachment settings.
const (
	FilesKey = Key + ".files"
	// NamedFiles attaches local files referenced by absolute path in replies and strips the bare path from text.
	NamedFiles = FilesKey + ".named"
	// StrictFiles restricts attachments to media caches, SendableFolders, and optionally recently modified files.
	StrictFiles = FilesKey + ".strict"
	// RecentFiles and RecentWindow allow attaching recently modified files under strict sending.
	RecentFiles  = FilesKey + ".trust_recent"
	RecentWindow = FilesKey + ".recent_window"
	// SendableFolders lists folders allowed for attachments even under strict sending (excluding credential paths).
	SendableFolders = FilesKey + ".folders"
)
