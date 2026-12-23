// Package gateway manages chat app connections, incoming message routing, and outgoing reply delivery.
package gateway

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// Platform describes a chat app integration supported by icebath.
type Platform struct {
	// App identifier recorded as session source and config key (for example "telegram"), and its user-facing title.
	Name, Title string
	// Short description of the app.
	About string
	// Message size limit measured by Measure, or in runes when Measure is nil (0 means unlimited).
	Limit   int
	Measure func(text string) int
	// Dynamic per-profile size limit (when nil, Limit applies to all profiles).
	LimitOf func(cfg *config.Config) int
	// Converts reply Markdown into platform-native markup or plain text (nil uses markup.Native).
	Render func(markdown string) string
	// Indicates whether users can click interactive buttons on messages.
	Buttons bool
	// Maximum interactive buttons per message (0 means unlimited). Excess choices fall back to lists or numbered text.
	MostButtons int
	// LongestLabel caps button or list choice text length (0 means unlimited). Longer choices fall back to numbered text.
	LongestLabel int
	// Indicates whether the platform supports select-menu choice lists via Outgoing.List.
	Lists bool
	// Dynamic per-profile choice capabilities (when nil, Buttons, MostButtons, and Lists apply to all profiles).
	ChoicesOf func(cfg *config.Config) (buttons bool, most int, lists bool)
	// Maximum images grouped into a single album message. Other files and values <2 send one file per message.
	MostFiles int
	// MostParts is the most messages one reply may take; a reply needing more is uploaded whole as a Markdown file instead, so a
	// runaway reply never floods the chat (and the bot is not rate banned) and no text is cut. Values below 2 mean no cap.
	MostParts int
	// ThreadedReplies reports that a reply under a message joins a thread keyed by that message's ID, so a scheduled result posted in
	// the chat itself is continued from its own thread too.
	ThreadedReplies bool
	// In direct chats, scopes sessions to the entire chat rather than individual threads or topics (for example Telegram topics).
	SharedThreads bool
	// Disables voice/audio reply synthesis for text-only or programmatic platforms.
	Soundless bool
	// Target audio file extension for voice messages (for example "ogg", "m4a", "amr"), or empty to send audio unmodified.
	VoiceFormat string
	// Maximum voice message duration (0 means unlimited). Longer audio is sent as a regular audio file.
	VoiceLongest time.Duration
	// Formatting and attachment guidance injected into the agent prompt for this platform.
	Hint string
	// Dynamic per-profile formatting guidance (when nil, Hint applies to all profiles).
	HintOf func(cfg *config.Config) string
	// Parses a target address string into a Chat when chat IDs contain colons.
	Address func(address string) Chat
	// Access control shape defining authorization settings for this platform.
	Access access.Shape
	// Reports whether cfg has all required settings (such as a bot token) to connect.
	Ready func(cfg *config.Config) bool
	// Establishes the platform connection for link and dispatches incoming messages until closed.
	Connect func(ctx context.Context, link *Link) (Connection, error)
	// Returns the configured OAuth/app sign-in credentials for sharing with other features, or false if none.
	SignIn func(cfg *config.Config) (SignIn, bool)
	// Reports whether this chat app carries every chat of cfg's profile, so the gateway connects no other chat app there (a relay
	// connector stamped into the environment of a hosted deployment). Nil never claims the profile.
	Exclusive func(cfg *config.Config) bool
	// Shareable reports that several profiles may hold this chat app's connecting credential at once, because each runs its own
	// connection with it, so an identical credential in two profiles is never a collision.
	Shareable bool
	// IDFree reports that the agent never needs the real IDs of people and chats on this chat app, because people are mentioned by
	// name there, so a profile that hides chat IDs shows the agent digests of them instead (described.go).
	IDFree bool
}

// SignIn stores shared app registration credentials for a provider.
type SignIn struct {
	Provider, Tenant, Client, Secret, Login string
}

// SignIn returns the first configured SignIn matching provider across registered platforms.
func (g *Gateway) SignIn(cfg *config.Config, provider string) (SignIn, string, bool) {
	for _, platform := range g.Platforms(cfg) {
		if platform.SignIn == nil {
			continue
		}
		if signin, ok := platform.SignIn(cfg); ok && signin.Provider == provider {
			return signin, platform.Title, true
		}
	}
	return SignIn{}, "", false
}

// Told returns the formatting hint for cfg.
func (p Platform) Told(cfg *config.Config) string {
	if p.HintOf != nil {
		return p.HintOf(cfg)
	}
	return p.Hint
}

// Platforms implements Registrant so a Platform can register itself directly.
func (p Platform) Platforms(*config.Config) []Platform {
	return []Platform{p}
}

// limit returns the message size limit for cfg, or 0 if unlimited.
func (p Platform) limit(cfg *config.Config) int {
	if p.LimitOf != nil {
		return p.LimitOf(cfg)
	}
	return p.Limit
}

// choices returns button and list capabilities for cfg.
func (p Platform) choices(cfg *config.Config) (buttons bool, most int, lists bool) {
	if p.ChoicesOf != nil {
		return p.ChoicesOf(cfg)
	}
	return p.Buttons, p.MostButtons, p.Lists
}

// bundles groups images up to MostFiles per message while keeping all other attachments in separate messages.
func (p Platform) bundles(files []File) [][]File {
	var out [][]File
	open := -1
	for _, file := range files {
		switch {
		case p.MostFiles < 2 || file.Kind != Image:
			out = append(out, []File{file})
		case open >= 0 && len(out[open]) < p.MostFiles:
			out[open] = append(out[open], file)
		default:
			out = append(out, []File{file})
			open = len(out) - 1
		}
	}
	return out
}

// measure returns text length according to the platform's size limit rules.
func (p Platform) measure(text string) int {
	if p.Measure != nil {
		return p.Measure(text)
	}
	return len([]rune(text))
}

// render converts Markdown into the platform's display markup.
func (p Platform) render(markdown string) string {
	if p.Render != nil {
		return p.Render(markdown)
	}
	// Default platforms accept Markdown natively except subtext lines.
	return markup.Render(markdown, markup.Native)
}

type Registrant interface {
	// Platforms returns chat apps provided by this registrant for cfg.
	Platforms(cfg *config.Config) []Platform
}

// Agent connects the gateway to the session runner and agent backend.
type Agent interface {
	// Send dispatches a user message or slash command to session.
	Send(ctx context.Context, session string, said Said) error
	// Follow streams session events until ctx ends, the session is released, or the subscriber falls behind.
	// If hold is true, loads an unloaded session first, or returns a nil channel for idle sessions otherwise.
	Follow(ctx context.Context, session string, hold bool) (<-chan Event, error)
	// Stop aborts the active reply in session.
	Stop(ctx context.Context, session string) error
	// Approve submits choice (including deny) for a pending approval prompt.
	Approve(ctx context.Context, session, id, choice string) error
	// Answer submits selected choices or text for a pending question, or empty values to skip.
	Answer(ctx context.Context, session, set, question string, values []string) error
	// Leave closes left with reason as the chat switches to next, routing hook output to next.
	Leave(ctx context.Context, left, next, reason string) error
	// Outgrown finalizes left after context-window exhaustion, migrating queued messages to next (or continuing in left if next is empty).
	Outgrown(ctx context.Context, left, next string) (Outgrowth, error)
	// Tune applies updated chat instructions, skills, model, and writable directories to session.
	Tune(ctx context.Context, session string, tuning Tuning) error
	// Retract deletes or marks a user message as withdrawn in session and updates quoted references via reworded.
	Retract(ctx context.Context, session, id string, reworded map[string]string) error
	// Hold acquires ownership of session in this process, returning *sessions.Elsewhere if owned by another process.
	Hold(ctx context.Context, session string) error
	// Release schedules session release after its active command delivers output so another process can acquire it.
	Release(ctx context.Context, session string) error
	// Drop immediately releases ownership of session in this process if held locally.
	Drop(ctx context.Context, session string) error
}

// Speech provides speech-to-text and text-to-speech capabilities for chats and voice rooms.
type Speech interface {
	// Transcribe converts an audio file to text, returning empty if no speech is detected.
	Transcribe(ctx context.Context, cfg *config.Config, path string, live bool) (string, error)
	// Length returns the duration of an audio file, or false if unknown.
	Length(ctx context.Context, cfg *config.Config, path string) (time.Duration, bool)
	// Speaks reports whether TTS synthesis is currently available for cfg.
	Speaks(cfg *config.Config) bool
	// Speak synthesizes text into audio files formatted for platform.
	Speak(ctx context.Context, cfg *config.Config, platform, text string) ([]File, error)
	// Read streams live TTS synthesis of a reply into into.
	Read(ctx context.Context, cfg *config.Config, platform string, into Talk) Reading
	// Voiced returns path or a converted temporary file in the target voice format, or false if conversion fails.
	Voiced(ctx context.Context, cfg *config.Config, path, format string) (string, bool)
}

// Outgrowth describes queued state transferred after context-window exhaustion.
type Outgrowth struct {
	// Again indicates the failed message will be retried, and Message is its chat app ID if available.
	Again   bool
	Message string
	// Carried is the number of queued follow-up messages moved to the replacement session.
	Carried int
}

// Tuning specifies chat-level overrides applied to a session.
type Tuning struct {
	// Additional system instructions appended for this chat.
	Instructions string
	// Skill names to load, or nil to use default skills.
	Skills []string
	// Configured provider and model overrides (empty falls back to profile defaults until changed via slash command).
	Provider, Model string
	// Writable lists directories the session may modify without prompting, besides its working directory.
	Writable []string
}

// Said packages an incoming user message for delivery to an Agent session.
type Said struct {
	Text string
	// Raw user input without added group context, quotes, or room notes, used for session titles and @mention resolution.
	Typed string
	// Formatted user message without prepended group context or room notes, stored in the session transcript.
	Written string
	// Platform message ID used for message retraction.
	ID string
	// Source chat app name (transfers session ownership if previously held by another client).
	Platform string
	// Local paths to attached files (images are also passed directly to the model).
	Files []File
	// Platform-handled commands included in command suggestions and /help output.
	Known []Command
	// Allowed command names (without leading slash) for this user, or nil if unrestricted.
	Commands []string
	// Grace window after reply start during which new messages queue instead of interrupting.
	Grace time.Duration
	// Spoken indicates voice input, and Cut indicates it interrupted active TTS playback.
	Spoken, Cut bool
	// Waits queues the message after active work regardless of interruption settings, deduplicating identical queued texts.
	Waits bool
	// By names the integration that sent a message nobody in the chat typed (Gateway.Inject), empty for a person's message. The
	// session records the message as the integration's, while From stays the person whose access it runs under and who answers
	// what it asks.
	By string
	// Sender identity and chat type (dm, group, channel) recorded for approval authority.
	From     Person
	ChatType string
	// Request keys a message the chat app may deliver again after an acknowledgement was lost, such as across a restart: the session
	// takes it once and answers a repeat with ErrTaken. Empty for input without a stable platform message ID.
	Request string
	// Chat is where the message was written, which with From, Platform and Intake lets the session check the sender's access again
	// before a message saved across a restart runs (Gateway.Readmits).
	Chat Chat
	// Intake names the profile whose chat app took the message in and whose access settings admitted its sender. A profile route hands
	// the message to another profile's session, so it differs from the session's profile there.
	Intake string
	// Media lists the retained copies of the attachments, which Files name by the same paths. The session records them with the
	// message, so they outlive the media cache until it has run and a restart restores them byte for byte (retain.go).
	Media []Retained
	// Guarded is why the sender may not lower a protection of the whole session, such as turning approvals off, or empty when they
	// may: the session answers other people too, or the chat restricts commands and the sender is no admin (principal.go). An agent
	// refuses with these words a command that would lower one, however the command was reached.
	Guarded string
	// Admin reports whether the sender is an admin of the chat: a command admin of a chat that restricts commands, or an access
	// approver. A chat with no command admins configured has no admin but its approvers, and a sender nobody could place is none.
	Admin bool
}

// Event reports a session state update, output delta, tool call, or prompt to the gateway.
type Event struct {
	// Persisted assistant message ID, text, and whether tool calls follow this interim output.
	Message int64
	Text    string
	Interim bool
	// Machinery marks a message answering a turn the agent started itself (a finished background process, a delegation result), so
	// a bare silence marker in it goes unsaid instead of drawing the no-reply notice a person's message gets.
	Machinery bool
	// Incremental reply text delta, and whether prior buffered draft text was discarded.
	Delta   string
	Restart bool
	// Out-of-band notice for the chat. Cut stops active TTS playback, and Failed marks the replied user message.
	Notice string
	Cut    bool
	Failed bool
	// Failure is the provider reason (a provider.Reason) a failed reply ended with, set beside Failed, and Resets is when the provider
	// said the failing limit lifts, zero when it gave no time.
	Failure string
	Resets  time.Time
	// Short schedules automatic deletion of the notice after NoticeLife.
	Short bool
	// Busy and Idle mark reply execution start and end.
	Busy, Idle bool
	// Human-readable non-tool activity status.
	Activity string
	// New session ID when compaction rolls over to a continuation session.
	Continued string
	// Updated slice of pending approval prompts, oldest first, when changed.
	Approvals []Approval
	Prompted  bool
	// Updated pending question set, or nil when cleared, when changed.
	Questions *Questions
	Asked     bool
	// Tool call start and completion events (also emitted during transcript replay).
	Calls []Call
	// Model reasoning text preceding the message or tool calls.
	Reasoning string
	// Updated session model and context usage status.
	Standing *Standing
	// Busy-message outcome (TakenQueued, TakenSteered, TakenRedirected, TakenStopping) and optional one-time tip.
	Taken string
	Tip   string
	// Current model step, step limit (0 if unlimited), requested model, and provider-reported model.
	Step, Steps   int
	Model, Served string
	// Warning marks agent warnings that can be suppressed by platform display settings.
	Warning bool
	// Optional end-of-reply summary line (tools, duration, tokens, cost).
	Summary string
	// Exhausted indicates the session exceeded the model context limit and will roll over via Agent.Outgrown.
	Exhausted bool
	// Quiet marks, on a Busy event, a turn whose chat shows only its final reply, such as a scheduled heartbeat: no typing, progress,
	// drafts, reasoning, live speech or activity notices. Approvals, questions and notices still show.
	Quiet bool
	// Turn marks the start of one reply of a busy stretch, told by an agent that runs a session's waiting messages back to back
	// with no idle moment between their replies. Such an agent tells every reply, after the Busy event of its stretch and before
	// anything the reply shows, and tells the reply in progress to a follower that begins in the middle of it. Next is set for a
	// reply that begins right behind another one of the stretch, which ends that one in the chat. Answers is the chat app's ID of
	// the message the reply answers, empty when the message has none or came from elsewhere. Unasked marks a reply nobody's message
	// started, such as one to a finished background command, a delegation result, a wakeup or the next step of a goal. Quiet is as
	// on a Busy event.
	Turn, Next, Unasked bool
	Answers             string
}

// Busy-message outcomes reported in Event.Taken.
const (
	// Queued until the active reply completes.
	TakenQueued = "queued"
	// Injected at the next reply step.
	TakenSteered = "steered"
	// Aborted the in-flight model request and redirected the reply.
	TakenRedirected = "redirected"
	// Aborted the active reply so this message runs next.
	TakenStopping = "stopping"
)

// Standing reports the active model and context usage for a session.
type Standing struct {
	// Active model identifier.
	Model string
	// Current context token count and model window size (0 if unknown).
	Used, Window int64
}

// Call reports the start or completion of a tool call during a reply.
type Call struct {
	// Call ID matching the start and end events.
	ID string
	// Tool name resolved against the tool registry for display labels.
	Tool string
	// JSON arguments passed to the tool (set on start).
	Arguments string
	// Completion and failure flags.
	Ended, Failed bool
	// Made lists local files the tool made for the person to receive, set when the call ends without failing, such as a spoken clip
	// or a generated picture. A final reply that does not send them itself is followed by them (follow.go produced). Voice asks for
	// the audio among them to be sent as a voice message.
	Made  []string
	Voice bool
}

// Actions is implemented by registrants that handle custom interactive button prefixes in chats.
type Actions interface {
	// Actions returns button data prefixes handled by this registrant (for example "inbox:").
	Actions() []string
	// Act handles a button press from an authorized user and returns an optional acknowledgment message.
	Act(ctx context.Context, action Action) (string, error)
}

// Action provides context for a registrant button press.
type Action struct {
	// Target profile and platform name.
	Profile, App string
	Chat         Chat
	// User who pressed the button.
	From Person
	// Button payload, message ID, and platform callback token.
	Press Press
	// Live connection for posting, editing, or deleting messages in response.
	Connection Connection
}

// Approval represents a pending user approval prompt.
type Approval struct {
	ID string
	// Command or action details and risk reason.
	Command, Reason string
	// Optional custom heading, or empty to use the default approval heading.
	Title string
	// Available choices in display order, with deny last.
	Choices []Choice
	// Expiration timestamp after which the prompt is denied automatically.
	Deadline time.Time
}

// Choice represents an option in an approval prompt.
type Choice struct {
	Value, Label string
}

// Questions represents a batch of questions presented to the user.
type Questions struct {
	ID        string
	Questions []Question
	// Display label for the caller (for example an extension name), or empty when sent by the agent.
	From string
}

// Question represents a single prompt question and its optional choices.
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
	// Closed restricts answers to Choices. Any other message cancels the question and routes normally.
	Closed bool
}

type Registry struct {
	registrants []Registrant
	// Enclosing Gateway, or nil for standalone registries.
	host *Gateway
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the enclosing Gateway so plugins can access profile connections.
func (r *Registry) Host() *Gateway {
	return r.host
}

// all flattens registrants across nested registries in registration order.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Platforms returns deduplicated chat platforms for cfg in registration order (first registration wins). A platform named like a
// surface that is no chat platform, such as one an extension calls "tui", is left out: its name would be the surface of every message
// it delivers, and a remote chat would be taken for a person at a local client (surface.Reserved).
func (r *Registry) Platforms(cfg *config.Config) []Platform {
	var out []Platform
	for _, registrant := range r.all() {
		for _, platform := range registrant.Platforms(cfg) {
			if surface.Reserved(platform.Name) {
				continue
			}
			if !slices.ContainsFunc(out, func(p Platform) bool { return p.Name == platform.Name }) {
				out = append(out, platform)
			}
		}
	}
	return out
}

// Options returns a dynamic config.Option supplier listing registered platforms for cfg.
func (r *Registry) Options(cfg *config.Config) func() []config.Option {
	return func() []config.Option {
		var out []config.Option
		for _, platform := range r.Platforms(cfg) {
			out = append(out, config.Option{Value: platform.Name, Title: platform.Title, About: platform.About})
		}
		return out
	}
}

// Platform looks up a registered platform by case-insensitive name.
func (r *Registry) Platform(cfg *config.Config, name string) (Platform, bool) {
	for _, platform := range r.Platforms(cfg) {
		if strings.EqualFold(platform.Name, strings.TrimSpace(name)) {
			return platform, true
		}
	}
	return Platform{}, false
}

// capability finds the first registrant implementing T across nested registries.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// actor finds the first Actions registrant with a prefix matching data.
func (r *Registry) actor(data string) (Actions, bool) {
	for _, registrant := range r.all() {
		actions, ok := registrant.(Actions)
		if ok && slices.ContainsFunc(actions.Actions(), func(start string) bool { return start != "" && strings.HasPrefix(data, start) }) {
			return actions, true
		}
	}
	return nil, false
}

// close closes all io.Closer registrants in reverse registration order.
func (r *Registry) close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.all()) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

var (
	ErrNoAgent = errors.New("Sessions are unavailable here, so chat apps cannot respond.")
	// ErrOffline indicates a profile has no live connection to the target chat app.
	ErrOffline = errors.New("The chat app is not connected right now.")
)

// Gateway manages chat app links, route bindings, and session-to-chat delivery for scheduled profiles.
type Gateway struct {
	Registry
	config   *config.Config
	runner   *runner.Runner
	sessions *sessions.Registry
	access   *access.Access
	// Tool registry used to enforce file-read guards on outgoing attachments.
	guard *tools.Registry
	// Terminal manager used to translate sandbox file paths (nil for direct local paths).
	terminal *terminal.Terminal
	// Active run query interface for messaging tools (nil when no runner is attached).
	runs runs
	// Hooks and slash command registries for platform events and command menus (events.go).
	hooks    *hooks.Hooks
	commands *slash.Registry
	// Language resolver for session settings and user-facing notices (language.go).
	speak func(cfg *config.Config, told ...string) *lang.Language

	mu *memlock.Lock
	// Active links and process-lifetime connect/drop counts keyed by profile and platform.
	links   map[linkKey]*Link
	tallies map[linkKey]tally
	// Held while one link is created, rebuilt or retried, so two passes never replace the same link (link.go ensure).
	ensuring sync.Mutex
	// Active chat routes keyed by profile, platform, and peer.
	routes map[string]*route
	// Counter of cross-profile session moves observed by this process to guard concurrent route loads (moved.go).
	moves int
	// Active session event followers keyed by session ID.
	follows map[string]*follow
	// Cached group chat context histories and per-link load flags (context.go).
	places   map[string]*place
	listened map[linkKey]bool
	// Per-chat voice settings and recent live-room speech transcripts (voice.go).
	voiced  map[linkKey]map[string]string
	uttered map[string][]utterance
	// Unaddressed voice messages parked by chat and sender awaiting a follow-up mention (voice.go).
	parked map[string][]parkedVoice
	// Synchronization and open log files for per-profile tool call trails (trail.go).
	logging sync.Mutex
	trails  map[string]*logx.File
	// Key identifiers are digested with before they are logged (logids.go).
	logSalt logSalt
	// Cached secret-scan results keyed by file path and settled version (files.go).
	looked  map[string]string
	looking sync.Mutex
	// Reference counts for staged outgoing file copies in transit (files.go).
	copiesHeld map[string]int
	copying    sync.Mutex
	// Service running flag guarded by mu.
	up     bool
	ctx    context.Context
	cancel context.CancelFunc
	// WaitGroup tracking background gateway goroutines drained by Close.
	group sync.WaitGroup
	// Emergency-stop pause callback and per-chat notification tracking (paused.go).
	paused paused
	// Handlers links publish on the shared webhook listener (ingress.go).
	ingress ingress
	// Browser one-time code broker turns offer code cards to, nil until handed over (codecard.go).
	codes *browser.Codes
	// State behind the chat controls: mutes, paused reconnections, the restart hand-over, and parked-route notices (controls.go).
	controls controls
	// Provider sign-in hand-over and the sign-in running from a chat (login.go).
	login loginState
	// Chat apps last reported as turned off per profile because another chat app carries every chat there, guarded by mu (link.go keep).
	carried map[string]string
	// Retained input copies captured for messages not yet handed to their sessions, with how many messages hold each (retain.go).
	retaining leases
	// State around restarts, stops and idle sleep (restart.go, homes.go, loops.go, sleep.go).
	lifecycle lifecycle
	// Model catalog host whose catalogs the service fetches again as they age, nil until handed over, guarded by mu (housekeep.go).
	catalogs Catalogs
	// Chats owed the back online notice after a planned restart and the store warnings already sent, guarded by startup (startup.go).
	startup startup
}

// linkKey identifies a profile's connection to a platform.
type linkKey struct {
	profile, platform string
}

// New creates a Gateway and registers gateway and access configuration schemas.
func New(cfg *config.Config, host *runner.Runner, stores *sessions.Registry, guard *tools.Registry, engine *access.Access,
	sandboxes *terminal.Terminal, events *hooks.Hooks, commands *slash.Registry) *Gateway {
	g := &Gateway{config: cfg, runner: host, sessions: stores, guard: guard, access: engine, terminal: sandboxes, hooks: events,
		commands: commands, mu: memlock.New("gateway"), links: map[linkKey]*Link{}, tallies: map[linkKey]tally{},
		routes: map[string]*route{}, follows: map[string]*follow{}}
	g.Registry.host = g
	if host != nil {
		g.runs = host
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	gatewayconfig.Register(cfg)
	accessconfig.Register(cfg)
	return g
}

// Register adds a registrant, attaching nested registries to this Gateway.
func (g *Gateway) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}

// agent returns the registered Agent capability, or false if unavailable.
func (g *Gateway) agent() (Agent, bool) {
	return capability[Agent](&g.Registry)
}

// speech returns the registered Speech capability, or false if unavailable.
func (g *Gateway) speech() (Speech, bool) {
	return capability[Speech](&g.Registry)
}

// settings returns the Config view for profile, or the root config when profile is empty.
func (g *Gateway) settings(profile string) *config.Config {
	if profile == "" {
		return g.config
	}
	return g.config.In(profile)
}

// store opens the session store for cfg.
func (g *Gateway) store(cfg *config.Config) (sessions.Store, error) {
	return g.sessions.Of(cfg)
}

// Wanted reports whether platform is enabled and has all required settings to connect in cfg.
func Wanted(cfg *config.Config, platform Platform) bool {
	return cfg.GetBool(gatewayconfig.Enabled(platform.Name)) && (platform.Ready == nil || platform.Ready(cfg))
}

// Chosen reports whether the user explicitly enabled platform in cfg.
func Chosen(cfg *config.Config, platform Platform) bool {
	key := gatewayconfig.Enabled(platform.Name)
	return cfg.GetBool(key) && cfg.Configured(key)
}

// Unready says in a sentence why platform does not connect in cfg's profile and what to do about it: it is turned off, or it misses
// required settings. It returns "" when platform is Wanted.
func Unready(cfg *config.Config, platform Platform) string {
	switch {
	case !cfg.GetBool(gatewayconfig.Enabled(platform.Name)):
		return platform.Title + " is turned off. Turn it on with /chatapps on " + platform.Name + " first."
	case platform.Ready != nil && !platform.Ready(cfg):
		return platform.Title + " is missing required settings. Fill them in with /settings " + gatewayconfig.Platform(platform.Name) +
			", and it connects."
	}
	return ""
}

// carriedOff says that carrier carries every chat of cfg's profile, so platform stays off, and where to let platform connect beside
// it to do what to says (a phrase such as "connect it").
func carriedOff(cfg *config.Config, carrier, platform Platform, to string) string {
	return carrier.Title + " carries every chat of " + cfg.Profile() + ", so " + platform.Title + " stays off. Turn on Direct apps " +
		"alongside with /settings " + gatewayconfig.Platform(carrier.Name) + " to " + to + "."
}

// carrier returns the chat app that carries every chat of cfg's profile, and whether one does.
func (g *Gateway) carrier(cfg *config.Config) (Platform, bool) {
	for _, platform := range g.Platforms(cfg) {
		if platform.Exclusive != nil && Wanted(cfg, platform) && platform.Exclusive(cfg) {
			return platform, true
		}
	}
	return Platform{}, false
}

// wanted reports whether the gateway connects platform for cfg: it is Wanted, and no other chat app carries every chat of the profile.
func (g *Gateway) wanted(cfg *config.Config, platform Platform) bool {
	if !Wanted(cfg, platform) {
		return false
	}
	carrier, carried := g.carrier(cfg)
	return !carried || carrier.Name == platform.Name
}

// Apps invokes each with the title and connected-when-scheduled status of every registered platform in cfg.
func (g *Gateway) Apps(cfg *config.Config, each func(title string, set bool)) {
	for _, platform := range g.Platforms(cfg) {
		each(platform.Title, g.wanted(cfg, platform))
	}
}

// Access returns access-engine metadata for all registered platforms in cfg.
func (g *Gateway) Access(cfg *config.Config) []access.App {
	var apps []access.App
	for _, platform := range g.Platforms(cfg) {
		apps = append(apps, access.App{Name: platform.Name, Title: platform.Title, Shape: platform.Access, On: g.wanted(cfg, platform)})
	}
	return apps
}

// Sources returns registered platforms formatted as runner session sources.
func (g *Gateway) Sources() []runner.Source {
	var out []runner.Source
	for _, platform := range g.Platforms(g.config) {
		out = append(out, runner.Source{Name: platform.Name, Title: platform.Title})
	}
	return out
}

// background runs work in a tracked goroutine waited on by Close. A panic in it is logged and ends that work alone (crash.go).
func (g *Gateway) background(work func()) {
	g.group.Add(1)
	go func() {
		defer g.group.Done()
		defer g.spared(nil, "running a background task of the chat app service")
		work()
	}()
}

// Close shuts down all links, session followers, and registrants, waiting up to closeWait for background work.
func (g *Gateway) Close() error {
	g.cancel()
	g.mu.Lock()
	g.up = false
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.links = map[linkKey]*Link{}
	g.mu.Unlock()
	var errs []error
	for _, link := range links {
		errs = append(errs, link.close())
	}
	done := make(chan struct{})
	go func() {
		g.group.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
	g.closeTrails()
	return errors.Join(append(errs, g.Registry.close())...)
}
