package gateway

import (
	"context"
	"io"
	"net/http"
	"time"
	"unicode/utf8"
)

// Chat kind identifiers recorded in session metadata.
const (
	// Direct one-on-one chat with the bot.
	Direct = "dm"
	// Multi-user group chat.
	Group = "group"
	// Server or workspace channel (for example a Slack channel).
	Channel = "channel"
)

// Attachment media kind constants.
const (
	Image    = "image"
	Audio    = "audio"
	Video    = "video"
	Document = "document"
	// Recorded voice message rendered as a voice bubble.
	Voice = "voice"
	// Looping silent video/GIF animation.
	Animation = "animation"
	Sticker   = "sticker"
)

// Chat identifies a conversation location and optional thread or topic on a chat platform.
type Chat struct {
	// Platform chat ID.
	ID string `json:"id"`
	// Direct, Group, or Channel.
	Kind string `json:"kind,omitempty"`
	// Platform-provided chat title (for example a group name).
	Title string `json:"title,omitempty"`
	// Thread or topic ID inside the chat, empty outside a thread.
	Thread string `json:"thread,omitempty"`
	// Platform-provided thread or topic title when available.
	Topic string `json:"topic,omitempty"`
	// Server, workspace, or team ID containing the chat, or empty.
	Scope string `json:"scope,omitempty"`
}

// Person identifies a message sender on a chat platform.
type Person struct {
	// Platform user ID.
	ID string `json:"id"`
	// Display name on the platform.
	Name string `json:"name,omitempty"`
	// Alternate identifiers such as handles, phone numbers, or email addresses.
	Aliases []string `json:"aliases,omitempty"`
	// True if the sender is another bot.
	Bot bool `json:"bot,omitempty"`
	// Server or workspace roles assigned to the user.
	Roles []string `json:"roles,omitempty"`
	// Platform-reported BCP 47 language code (for example "de" or "pt-BR"), or empty.
	Language string `json:"language,omitempty"`
}

// File describes an incoming or outgoing attachment.
type File struct {
	// Image, Audio, Video, Document, Voice, Animation, or Sticker.
	Kind string
	// Sender filename and MIME type, when reported.
	Name, MIME string
	// Size in bytes (0 if unknown).
	Size int64
	// Audio/video duration in seconds (0 if unknown).
	Seconds float64
	// Direct download URL for incoming attachments.
	URL string
	// Platform file ID used by Fetcher connections when URLs are unavailable.
	ID string
	// Local filesystem path for outgoing files or cached downloads.
	Path string
	// Optional caption text attached to the file.
	Caption string
	// Replied marks an incoming attachment taken from the message being replied to rather than sent with this one.
	Replied bool
}

// Quote represents the target message of a reply.
type Quote struct {
	ID   string
	From Person
	Text string
	// True if the quoted message was sent by this bot.
	Own bool
	// Scheduled marks a quoted message a scheduled delivery posted: a past report the reply refers to, not a new instruction. The
	// gateway sets it from what its deliveries posted.
	Scheduled bool
}

// Press represents an interactive button press on a bot message.
type Press struct {
	// Button callback payload data.
	Data string
	// ID of the message containing the button.
	Message string
	// Platform callback token required to acknowledge the press.
	Token string
}

// Message represents an incoming chat message, button press, edit, withdrawal, or reaction.
type Message struct {
	// Platform message ID, preserved across repeated deliveries.
	ID   string
	Chat Chat
	From Person
	Text string
	// Attached files.
	Files []File
	// Replied-to message, or nil.
	Reply *Quote
	// True if the message mentions or replies to this bot.
	Mentioned bool
	// True if the message mentions other bots and not this one.
	Others bool
	// True if the platform indicates the bot already participates in this thread.
	Joined bool
	// Interactive button press payload, or nil for regular messages.
	Press *Press
	// True if this is an edit of a previously sent message with the same ID.
	Edited bool
	// True if the user deleted or withdrew the message with ID, clearing retained context without replying.
	Withdrawn bool
	// Queues the message until active work finishes, deduplicating identical waiting messages.
	Waits bool
	// True if the user clicked a platform stop/abort control on an active draft.
	Stop bool
	// True for transcribed voice-room audio (empty transcriptions are dropped).
	Spoken bool
	// True if spoken input barged in over active TTS playback.
	Cut bool
	// True for ephemeral command invocations (such as Slack slash commands) visible only to the sender.
	Private bool
	// Emoji reaction added to or removed from a chat message, or nil.
	Reaction *Reaction
	// Message timestamp (defaults to arrival time if omitted by the platform).
	Time time.Time
	// Agent profile the transport routed this message to, such as a relay connector serving several agents from one link. It is
	// honored before profile route rules; empty leaves routing to the rules.
	Profile string
	// Name the transport gave a thread it created for this message. The thread's title then follows the session title like a thread
	// the gateway created.
	Titled string
	// Read-only messages surrounding this one, oldest first, attached by the transport for reference: they are recorded as chat
	// context and never answered.
	Context []Message
	// Taken, when set, is called once: with nil when the message reached its session or was dropped for good, or with the error that
	// kept it from its session. A transport that redelivers unacknowledged messages acknowledges only the ones taken.
	Taken func(error) `json:"-"`
	// Redelivers is true when the transport answers its chat app only after Taken reports, so a delivery refused as retryable
	// (ErrUnavailable) is delivered again by the chat app instead of being refused in the chat (parked.go).
	Redelivers bool

	// True when the user opened the chat without sending text, preparing the session silently (Link.Opened).
	opening bool
	// Attachments already downloaded and their download problems, set when the spoken mention check or a parked voice note fetched
	// them, so the turn does not download them again (nil until then).
	taken    []File
	problems []string
	// Voice transcripts keyed by downloaded path, set when the spoken mention check transcribed them, so the turn reuses them.
	heard map[string]hearing
	// IDs of the messages batched into this one after it (Link.burst), so whether a reply is expected answers for all of them.
	merged []string
	// True for synthetic messages injected via Gateway.Inject, with sender attribution and optional target route key
	injected bool
	by       string
	routeKey string
	// The burst the lane held when this stop or reset arrived behind it: an accepted stop or reset drops it, anything else hands it
	// back to the lane ahead of what follows (burst.go). Nil for other messages.
	held *heldBurst
}

// take calls the Taken callback once with err, if the transport set one.
func (m *Message) take(err error) {
	if m.Taken != nil {
		taken := m.Taken
		m.Taken = nil
		taken(err)
	}
}

// Reaction represents an emoji reaction added to or removed from a message.
type Reaction struct {
	// Target platform message ID.
	Message string
	Emoji   string
	// True if the reaction was removed.
	Removed bool
}

// Button defines an interactive choice rendered beneath a message.
type Button struct {
	Label string
	// Callback payload sent on click (kept short to fit platform limits).
	Data string
	// External URL opened instead of sending a callback.
	URL string
	// Visual style hint (ButtonGo, ButtonMain, ButtonStop), or empty for default.
	Style string
}

// Button style constants for platforms supporting colored buttons.
const (
	// Positive/confirm action (typically green).
	ButtonGo = "go"
	// Primary highlighted action.
	ButtonMain = "main"
	// Destructive/deny action (typically red).
	ButtonStop = "stop"
)

// Outgoing describes a message payload sent to a chat platform.
type Outgoing struct {
	// Rendered message text within the platform size limit.
	Text string
	// Target message ID to reply to, or empty.
	Reply string
	// Attached files, with Text serving as the caption where supported.
	Files []File
	// Rows of interactive buttons beneath the message.
	Buttons [][]Button
	// Suppresses push notifications when supported.
	Silent bool
	// True while streaming incremental edits to a draft or progress message (Settler.Settle is called when complete).
	Growing bool
	// Message role: Answer, Interim, Progress, or Aside (empty).
	Role string
	// Chat participants @mentioned in Text so platforms can emit native mention notifications.
	Mentions []Mention
	// Sends ephemerally to To (or Reply for private slash commands) when supported, falling back to public chat.
	Private bool
	// Recipient for ephemeral host notices in group chats, or empty when replying to private slash commands.
	To Person
	// Select-menu choices used instead of Buttons when choices exceed button limits on platforms with Lists.
	List []Button
	// Person whose message or command a prompt in a shared chat answers; platforms that restrict prompt buttons let only them and
	// admins press it. Empty outside prompts and in direct chats.
	Asker Person
}

// Mention maps a @mention substring in Text to a chat participant.
type Mention struct {
	Person Person
	// Matched substring (for example "@Ann") for platform-native mention substitution.
	Text string
}

// Outgoing message role constants.
const (
	// Out-of-band notices such as command output or error messages.
	Aside = ""
	// Intermediate agent message preceding tool calls.
	Interim = "interim"
	// Final reply message completing a turn.
	Answer = "answer"
	// Live tool progress lines or text-rendered task card.
	Progress = "progress"
)

// Sent records platform message IDs created by a send call.
type Sent struct {
	IDs []string
	// Thread ID created by the post (for example in a forum channel), or empty.
	Thread string
}

// ID returns the first posted message ID, or empty if none were returned.
func (s Sent) ID() string {
	if len(s.IDs) == 0 {
		return ""
	}
	return s.IDs[0]
}

// Connection represents a profile's active connection to a chat platform.
type Connection interface {
	// Send posts an outgoing message to chat.
	Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error)
	// Close shuts down the connection and its listeners.
	Close() error
}

// Editor is implemented by connections that support editing previously sent messages.
type Editor interface {
	Edit(ctx context.Context, chat Chat, id string, message Outgoing) error
}

// Deleter is implemented by connections that support deleting previously sent messages.
type Deleter interface {
	Delete(ctx context.Context, chat Chat, id string) error
}

// Typer is implemented by connections that support transient typing indicators.
type Typer interface {
	Typing(ctx context.Context, chat Chat) error
}

// Reactor is implemented by connections that support adding and removing emoji reactions.
type Reactor interface {
	React(ctx context.Context, chat Chat, id, emoji string) error
	Unreact(ctx context.Context, chat Chat, id, emoji string) error
}

// Marked is an optional Reactor interface restricting prompt reactions to a platform-supported subset (such as tapbacks).
type Marked interface {
	Marks() []string
}

// Pinner is implemented by connections that support pinning and unpinning chat messages.
type Pinner interface {
	Pin(ctx context.Context, chat Chat, id string) error
	Unpin(ctx context.Context, chat Chat, id string) error
}

// Acknowledger is implemented by connections that answer interactive button presses with optional feedback text.
type Acknowledger interface {
	Acknowledge(ctx context.Context, press Press, text string) error
}

// Fetcher is implemented by connections that download private attachments by file ID.
type Fetcher interface {
	Fetch(ctx context.Context, file File) (io.ReadCloser, error)
}

// Describer is implemented by connections that fetch metadata for a chat by ID.
type Describer interface {
	Describe(ctx context.Context, id string) (Chat, error)
}

// Lister is implemented by connections that enumerate accessible chats for directory tools.
type Lister interface {
	Chats(ctx context.Context) ([]Chat, error)
}

// Threader is implemented by connections that create threads under a message or standalone in a chat.
type Threader interface {
	Thread(ctx context.Context, chat Chat, under, name string) (Chat, error)
}

// Richer is implemented by connections that natively render full Markdown (such as tables) in one message or replacement edit.
// Returning done=false falls back to standard chunked delivery, while done=true with err suppresses immediate fallback so catch-up retries cleanly.
type Richer interface {
	Rich(ctx context.Context, chat Chat, into, markdown string, out Outgoing) (sent Sent, done bool, err error)
}

// RichDrafter is implemented by connections that render raw Markdown directly in streaming drafts.
type RichDrafter interface {
	DraftRich(ctx context.Context, chat Chat, markdown string) bool
}

// DirectThreader is implemented by connections that support creating threads inside direct chats.
type DirectThreader interface {
	Threader
	ThreadsDirect(chat Chat) bool
}

// Renamer is implemented by connections that support renaming chat threads.
// from is the last gateway-assigned title (empty if none), avoiding overwrites of user-renamed threads.
type Renamer interface {
	Rename(ctx context.Context, chat Chat, from, to string) error
}

// Topical is implemented by connections that look up or create forum topics by name.
type Topical interface {
	Topic(ctx context.Context, chat Chat, name string) (Chat, error)
}

// Historian is implemented by connections that fetch recent messages preceding a message ID.
type Historian interface {
	History(ctx context.Context, chat Chat, limit int, before string) ([]Message, error)
}

// Identified is implemented by connections that expose their signed-in bot account ID for single-profile locking.
type Identified interface {
	Identity() Person
}

// Finisher is implemented by request/response connections notified when a turn completes without further output.
type Finisher interface {
	Finished(ctx context.Context, chat Chat)
}

// Drafter is implemented by connections supporting ephemeral streaming reply drafts.
type Drafter interface {
	Draft(ctx context.Context, chat Chat, text string) error
}

// Settler is implemented by connections notified once a streamed message reaches its final form.
type Settler interface {
	Settle(ctx context.Context, chat Chat, id string) error
}

// Tasker is implemented by connections that display reply tool calls on a structured task card instead of text progress lines.
type Tasker interface {
	// Tasks creates or updates the task card for the active reply, falling back to text progress lines on error.
	Tasks(ctx context.Context, chat Chat, title string, tasks []Task) error
	// TasksDone finalizes the task card when the reply finishes or unfollows.
	TasksDone(ctx context.Context, chat Chat)
}

// StatusLine is implemented by connections with a dedicated thread status line showing current tool activity.
type StatusLine interface {
	ShowStatus(ctx context.Context, chat Chat, text string) error
}

// Task describes one tool call entry on a platform task card.
type Task struct {
	// Call ID matching the underlying Call events.
	ID string
	// Display label combining tool title and target subject.
	Title string
	// TaskRunning, TaskDone, or TaskFailed.
	Status string
}

// Task status constants.
const (
	TaskRunning = "running"
	TaskDone    = "done"
	TaskFailed  = "failed"
)

// Commander is implemented by connections that handle platform-specific slash commands directly.
type Commander interface {
	Command(ctx context.Context, message Message) (reply string, handled bool)
}

// Menu is implemented by connections that register an interactive slash command menu on the platform.
type Menu interface {
	Menu(ctx context.Context, commands []Command) error
}

// Command describes a slash command published to a platform command menu.
type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	// Steers marks commands that control active session work (restricted to authorized users in shared chats).
	Steers bool
	// Skill marks a command that loads a skill or skill bundle, which a size-limited menu describes more briefly.
	Skill bool
}

// Webhook is implemented by connections that receive inbound HTTP callbacks mounted on the gateway API server.
type Webhook interface {
	Posted(w http.ResponseWriter, r *http.Request)
}

// Talker is implemented by connections supporting live voice playback into a chat or room.
type Talker interface {
	Talk(ctx context.Context, chat Chat) (Talk, bool)
}

// Caller is implemented by connections supporting live voice rooms.
type Caller interface {
	// Join connects the bot to the user's current voice room, routing transcriptions to chat.
	Join(ctx context.Context, chat Chat, person Person) (Room, error)
	// Leave disconnects the bot from the server's active voice room, returning false if none was joined.
	Leave(ctx context.Context, chat Chat) (bool, error)
	// Room returns the active voice room for chat's server, or false if none.
	Room(chat Chat) (Room, bool)
}

// Worker is implemented by voice connections that emit audio progress cues at each reply stage.
type Worker interface {
	Working(ctx context.Context, chat Chat, stage int)
}

// Roomless is an optional Caller interface indicating an embedded connection has no voice-room support.
type Roomless interface {
	Roomless() bool
}

// Expecter is implemented by connections that know whether an incoming message needs a reply. known false lets the agent stay
// silent on that message; known true counts it as addressed to the bot; unknown leaves the chat's own silence rule in charge.
type Expecter interface {
	ReplyExpected(chat Chat, id string) (expected, known bool)
}

// Introducer is implemented by connections that add a session-stable identity line to the instructions of a chat, such as the bot's
// own handle in a group, or return empty to add nothing.
type Introducer interface {
	Introduce(chat Chat) string
}

// Triggered is implemented by connections whose tools act on a chat message by its ID, such as replying to, reacting to or pinning it.
// Triggering returns a note that names the message a reply answers, which the agent reads with that message only and the transcript
// never keeps, or empty when the tools are not offered.
type Triggered interface {
	Triggering(chat Chat, id string) string
}

// Holder is implemented by connections that buffer inbound messages before dispatching them (albums, bursts, pastes), so the
// gateway knows input is still on its way before it lets a profile stop, move or restart.
type Holder interface {
	Holding() bool
}

// Pending is implemented by connections that complete interactive sign-in or provisioning (such as scanning a QR code or
// entering a device code) asynchronously before becoming Connected.
type Pending interface {
	// Ready returns a channel closed when provisioning ends. On failure the connection calls Link.Lost before closing it, so a closed
	// channel with the link still connecting means success.
	Ready() <-chan struct{}
}

// Dormant is implemented by connections that can quiet themselves for a machine suspend without closing, such as a relay connector
// that has the far side buffer inbound messages while the machine sleeps and replays them when the link redials on wake.
type Dormant interface {
	// GoDormant asks the far side to buffer and closes the socket while keeping the redial armed. False means nothing is buffered and
	// the connection stays connected and serving, so the caller must not suspend.
	GoDormant(ctx context.Context) bool
	// HoldRedial parks the redial until ReleaseRedial or a cap; it must precede GoDormant, whose close arms the redial. False means the
	// hold did not take, so a suspend would be unprotected.
	HoldRedial() bool
	// ReleaseRedial lets the redial run again, for a suspend that did not land.
	ReleaseRedial() bool
}

// Fit is a connection's message limit and choice capabilities for one chat.
type Fit struct {
	// Limit is measured by Measure (runes when Measure is nil); 0 means unlimited.
	Limit   int
	Measure func(text string) int
	// Buttons, MostButtons and Lists mean what they mean on Platform.
	Buttons     bool
	MostButtons int
	Lists       bool
}

// Fitted is implemented by connections whose limit and choices differ per chat, such as a relay connector fronting several chat
// apps. Its answer takes precedence over the Platform's for that chat.
type Fitted interface {
	Fits(chat Chat) (Fit, bool)
}

// fit returns the message limit, measure and choices for chat: the connection's own answer when it is Fitted, else the Platform's
// for the link's profile.
func (l *Link) fit(chat Chat) Fit {
	if conn, err := l.connection(); err == nil {
		if fitted, ok := conn.(Fitted); ok {
			if own, ok := fitted.Fits(chat); ok {
				if own.Measure == nil {
					own.Measure = utf8.RuneCountInString
				}
				return own
			}
		}
	}
	fit := Fit{Limit: l.Platform.limit(l.Config), Measure: l.Platform.measure}
	fit.Buttons, fit.MostButtons, fit.Lists = l.Platform.choices(l.Config)
	return fit
}
