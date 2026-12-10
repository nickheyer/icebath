// Package gateway hosts the chat apps a profile answers people on, for example Telegram or Slack: the apps plugins register, the
// connection each profile keeps to every app it set up, what happens to the messages people write there, and how replies and run results
// go back to their chats
package gateway

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// A chat app icebath answers people on
type Platform struct {
	// The app name, which its chat sessions record as their source and its settings use as their key, for example telegram, and the title
	// a user knows the app by
	Name, Title string
	// A short phrase that describes the app to a person
	About string
	// Message size limit, counted by Measure, or in characters when Measure is nil. No limit when zero
	Limit   int
	Measure func(text string) int
	// The limit from the profile settings, for an app with a limit setting. When nil, Limit applies to every profile
	LimitOf func(cfg *config.Config) int
	// Writes reply Markdown the way the app shows text, for example its own markup or plain text. When nil the Markdown stays unchanged,
	// except that a small type line becomes a plain line (markup.Native)
	Render func(markdown string) string
	// People can press choices under its messages, so a prompt offers its answers as buttons rather than as commands to write
	Buttons bool
	// Most buttons one message there carries, no limit when zero: a question with more choices lists them in a menu where the app has
	// Lists, otherwise numbers each in the text for an answer by its number
	MostButtons int
	// LongestLabel is the most characters a button or a list choice shows there. A question with a longer choice numbers every choice in
	// the text, so no choice is cut. It is zero when the app has no label limit.
	LongestLabel int
	// People can pick from a list of choices that opens under a message, for example a select menu, which Outgoing.List fills
	Lists bool
	// Buttons, MostButtons and Lists from the profile settings, for an app that offers choices only for some profiles, for example an app
	// with a server that must reach this icebath to report a press. When nil the three fields apply to every profile
	ChoicesOf func(cfg *config.Config) (buttons bool, most int, lists bool)
	// Most images one message carries, which the app shows together, for example as an album. The images in a reply go in groups of this
	// size, and every other file goes in a separate message. Every file goes alone when zero or one
	MostFiles int
	// In a direct chat, every user session belongs to the whole chat and not to the thread where it was written. Topics in a Telegram chat
	// work this way: /resume in any thread lists these sessions and takes up any session that no other chat uses. When false, each thread
	// keeps separate sessions
	SharedThreads bool
	// The app has no audience for recordings, because it only carries text or its chats are with programs. No reply is read aloud into a
	// file for it, even when the profile or the chat asks for that
	Soundless bool
	// File extension the app plays as a voice message, for example ogg for Opus in Ogg, m4a or amr. A voice message in another format is
	// converted to this format before it is sent, when the profile speech can convert it. Empty when the app plays any sound format as a
	// voice message, or has no voice messages
	VoiceFormat string
	// Longest voice message the app plays, no limit when zero. A longer recording keeps its format, and the app shows it like any other
	// sound file
	VoiceLongest time.Duration
	// Writing advice for the agent: how the app shows text and what happens to the files a reply names
	Hint string
	// The advice from the profile settings, for an app with advice that depends on them. When nil, Hint applies to every profile
	HintOf func(cfg *config.Config) string
	// Reads the chat from an address, for an app with chat IDs that contain a colon, where cutting the address at its first colon can't
	// separate the chat from the thread. Nil when the address is cut at its first colon
	Address func(address string) Chat
	// The access shape, which decides the settings for who may write there
	Access access.Shape
	// Whether the profile settings have everything the app needs to connect, for example its bot token
	Ready func(cfg *config.Config) bool
	// Connects the profile account on the app. Arriving messages go to the link until the connection is closed, and a connection that
	// drops and does not recover on its own reports that to the link
	Connect func(ctx context.Context, link *Link) (Connection, error)
	// The app sign-in at its provider from the profile settings, which another feature from the same organisation shares instead of
	// keeping a second sign-in, for example the Teams app registration that Microsoft Graph uses. Nil when the app has no sign-in
	SignIn func(cfg *config.Config) (SignIn, bool)
}

// An app sign-in at its provider: the provider, for example microsoft, the organisation where the app is registered, its client ID and
// secret, and the sign-in address
type SignIn struct {
	Provider, Tenant, Client, Secret, Login string
}

// The provider sign-in from the first profile app that has a sign-in set, and the title of that app. False when no app has one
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

// Writing advice the agent gets for the app, from the profile settings
func (p Platform) Told(cfg *config.Config) string {
	if p.HintOf != nil {
		return p.HintOf(cfg)
	}
	return p.Hint
}

// A chat app is a registrant of itself, so a plugin registers the one it connects
func (p Platform) Platforms(*config.Config) []Platform {
	return []Platform{p}
}

// The app message size limit for the given profile settings, no limit when zero
func (p Platform) limit(cfg *config.Config) int {
	if p.LimitOf != nil {
		return p.LimitOf(cfg)
	}
	return p.Limit
}

// Whether people can press choices under its messages, the most buttons one message carries, and whether they can pick from lists, for
// the given profile settings
func (p Platform) choices(cfg *config.Config) (buttons bool, most int, lists bool) {
	if p.ChoicesOf != nil {
		return p.ChoicesOf(cfg)
	}
	return p.Buttons, p.MostButtons, p.Lists
}

// Groups reply files into messages. Images go together, up to the app limit per message, at the position of the
// first image in the group. Every other file, including voice messages, stickers and animations, goes in a separate message at its own
// position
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

// Text length counted the way the app counts it toward its limit
func (p Platform) measure(text string) int {
	if p.Measure != nil {
		return p.Measure(text)
	}
	return len([]rune(text))
}

// The Markdown converted to how the app shows text
func (p Platform) render(markdown string) string {
	if p.Render != nil {
		return p.Render(markdown)
	}
	// An app that takes Markdown as it is gets it so, but for a line of small type, which no such app is known to show
	return markup.Render(markdown, markup.Native)
}

type Registrant interface {
	// Chat apps the registrant connects for the profile in the settings, for example apps from extensions the profile installed, in
	// addition to the apps every profile has
	Platforms(cfg *config.Config) []Platform
}

// The agent that answers people who write in chats, from the host point of view. The registrant that runs sessions implements this
// interface too, and does not register any chat apps itself
type Agent interface {
	// Sends what a user wrote into the session: a server command runs, and anything else waits as the next message to read
	Send(ctx context.Context, session string, said Said) error
	// Streams what the session does from now on, in order, on a channel that closes when the context ends, the agent releases the session,
	// or the listener falls too far behind. When hold is true the agent first takes up a session it does not hold yet. Otherwise such a
	// session is not followed, because it does nothing to report, and the channel is nil
	Follow(ctx context.Context, session string, hold bool) (<-chan Event, error)
	// Stops the reply running in the session
	Stop(ctx context.Context, session string) error
	// Answers the approval prompt with the given ID using one of the choices it accepts, which include deny
	Approve(ctx context.Context, session, id, choice string) error
	// Answers one question in the set the agent asked with the picked choices or the typed text. A skipped question has no values
	Answer(ctx context.Context, session, set, question string, values []string) error
	// Ends the session a chat leaves for the next session, with the given reason: its reply stops, its hooks learn that it ended, and
	// their output goes to the next session
	Leave(ctx context.Context, left, next, reason string) error
	// Ends the session a chat leaves after a reply failed on it for outgrowing the model's context window, as Leave does for a reset, once
	// next took the messages that waited behind that reply and, where it may, the failed message to send again. With next empty, left goes on
	Outgrown(ctx context.Context, left, next string) (Outgrowth, error)
	// Makes the session follow the current chat rules from now on. Each part replaces what the rules said before
	Tune(ctx context.Context, session string, tuning Tuning) error
	// Retracts the message a user sent the session, by the ID their chat app uses for it. If the agent has not read the message yet, it
	// never reads it. If the agent read it, the session record becomes a line saying the message was taken back. Reworded maps each line
	// the session saw from this message inside other messages to its replacement text
	Retract(ctx context.Context, session, id string, reworded map[string]string) error
	// Takes the session up in this process, refused with *sessions.Elsewhere while another icebath runs it
	Hold(ctx context.Context, session string) error
	// Releases the session this process runs after the command running in it has delivered its note, so another icebath may take it up
	Release(ctx context.Context, session string) error
	// Releases the session this process runs right away, so it is usable wherever a user opens it. It has no effect on a session that
	// runs elsewhere
	Drop(ctx context.Context, session string) error
}

// Speech for the chats from the host point of view: it turns speech into text and text into speech. The registrant that has speech
// implements this interface too, for transcribing what people say and reading replies aloud
type Speech interface {
	// Transcribes the recording in the file, returning no text when nothing was said. Live means it was heard in a room rather than sent,
	// where the recognizer output for silence counts as nothing said
	Transcribe(ctx context.Context, cfg *config.Config, path string, live bool) (string, error)
	// How long the recording in the file lasts, false when the length is unknown
	Length(ctx context.Context, cfg *config.Config, path string) (time.Duration, bool)
	// Whether the profile voice can read aloud now
	Speaks(cfg *config.Config) bool
	// Reads the text aloud into files in the format the app accepts, as voice messages where the app has them
	Speak(ctx context.Context, cfg *config.Config, platform, text string) ([]File, error)
	// Reads a reply aloud while it is written, into what a connection plays
	Read(ctx context.Context, cfg *config.Config, platform string, into Talk) Reading
	// The recording converted to the voice message format an app plays, named by its file extension: the file itself when it already has
	// that format, otherwise a converted copy that the caller deletes. False when no copy can be made
	Voiced(ctx context.Context, cfg *config.Config, path, format string) (string, bool)
}

// What the next session of a chat took from the session that outgrew the model's context window
type Outgrowth struct {
	// The message of the reply that failed is sent again in the next session. Message is its id in the chat app, empty for one that has
	// none
	Again   bool
	Message string
	// Messages that waited behind the reply that failed and go on in the next session
	Carried int
}

// Chat rules for the session the chat talks to
type Tuning struct {
	// Extra instructions for the agent in that chat, on top of the instructions for every session. Empty adds nothing
	Instructions string
	// Skills for the session to load. When nil the session loads the default skills
	Skills []string
	// The provider and the model that answer there. When either is empty, the chat uses the model new sessions use. A model the user
	// picks in the chat afterwards stays until the rules set a different model
	Provider, Model string
	// Writable lists the folders the session changes without asking, besides its own folder.
	Writable []string
}

// A user message in the form the agent receives
type Said struct {
	Text string
	// The words the user typed alone, without what the chat adds above them for the agent, such as the other messages of a group chat,
	// the message answered or the room's note. A session's title is made from them, and only they attach what their @ references name.
	// Empty for a command, and when the user typed nothing, such as for a voice message alone, where the title is made from Written
	Typed string
	// The message as its writer wrote it, with the message it answers, their name in a group chat and its files, without the other
	// messages of the chat or the room's note above it for the agent: what the session shows of it, and what the hooks and memory read.
	// Empty when it is Text
	Written string
	// Message ID in the chat app, which the agent uses to find the message when the user retracts it there
	ID string
	// Name of the chat app where it was written. The app takes the session over when another client had it, for example the terminal
	// app where a user continued before the session moved here
	Platform string
	// Local files the message carried, which the agent reads with its tools. The model also sees the images among them
	Files []File
	// Commands that the chat answers itself. The reply to a mistyped command suggests the closest matches among them, and command lists
	// such as /help show them next to the server commands
	Known []Command
	// The commands the user may run in the chat, by name without the slash, when the profile limits them. Command lists such as /help
	// show only these. Nil when the user may run every command
	Commands []string
	// A message that arrives within this long after the reply begins waits for the reply to end, even when the session settings would
	// make it stop the reply: the second of two messages sent in a row is no reason to drop what the first began
	Grace time.Duration
	// The user said it aloud, in a voice message or in a room, and said it over a reply that was being read aloud to them
	Spoken, Cut bool
	// It can wait: a busy session takes it up after the current work ends, no matter what the session settings do with messages that
	// arrive meanwhile. A waiting message that repeats an already waiting message adds nothing
	Waits bool
	// Who wrote the message in the chat app and what kind of chat it is (dm, group, channel), which approval authority records for the turn
	From     Person
	ChatType string
}

// Something a session does, reported to its chat. Each event reports one such thing, and some details travel with another one: the tool
// calls and thinking behind an agent message, whether a notice is a warning, the tip that comes with a message outcome, and the
// reply progress
type Event struct {
	// A message the agent wrote, in its stored form: its ID in the session transcript, its text, and whether the reply continues after
	// it because the agent called tools with it
	Message int64
	Text    string
	Interim bool
	// New text added to the reply, and whether the reply text written so far was dropped first
	Delta   string
	Restart bool
	// A notice for the user next to the reply, for example what a command did or why a reply failed. Cut means it reports a reply that
	// stopped before its end, so any part still being read aloud stops too. Failed means it explains why the reply failed, so the app
	// marks the answered message as failed where it marks messages
	Notice string
	Cut    bool
	Failed bool
	// The notice is short, such as what a command did or that a reply was stopped, and is taken back once Notice lifetime passed, on an
	// app that takes messages back
	Short bool
	// The agent started on a reply, or ended one
	Busy, Idle bool
	// Agent activity besides writing, for example the tool it runs, as a line a user reads
	Activity string
	// The session where the chat continues from now on, after a compression moved it there
	Continued string
	// Approval prompts waiting for the user, oldest first, when they changed: none once nothing waits
	Approvals []Approval
	Prompted  bool
	// Open questions for the user, nil once none wait, when they changed
	Questions *Questions
	Asked     bool
	// Tool calls that started or ended: the calls an agent message makes, which start with that message, or the call with a result that
	// came back. When the session transcript is read out while following it, it also reports calls from earlier replies
	Calls []Call
	// Model reasoning before the message, or before the tool calls when the event has no message. It comes with them
	Reasoning string
	// Session status, when it changed
	Standing *Standing
	// The outcome for a message the user sent while the agent worked on a reply: TakenQueued, TakenSteered, TakenRedirected or
	// TakenStopping. Tip is advice the agent gives a user the first time, for example which command changes that outcome. Empty when there
	// is no tip
	Taken string
	Tip   string
	// Reply progress so far: the model calls the reply made and the call limit, which is zero when unlimited. Model is the model its last
	// call requested and Served the model the provider reports as serving it, empty when unknown. They come
	// with the reply messages and tool calls and with the outcome for a message sent meanwhile
	Step, Steps   int
	Model, Served string
	// The notice is an agent warning, for example a fallback model in use or why a reply failed, which the app settings may keep out of
	// its chats
	Warning bool
	// Summary line for a reply that ended, sent with the end of the reply: what its tool calls did, how long it took, its tokens and its
	// cost. Empty when there is no summary. A chat gets it when the app settings ask for it
	Summary string
	// The reply failed because its session no longer fits the model's context window, however much it was shortened. It comes after the
	// notice of the failure, and the chat goes on in a new session, which takes what waited behind the reply (Agent.Outgrown)
	Exhausted bool
}

// The outcome for a message sent while the agent worked on a reply
const (
	// It waits for the reply to end
	TakenQueued = "queued"
	// The agent reads it at the next reply step
	TakenSteered = "steered"
	// It stopped the model request in flight, and the reply goes on with it
	TakenRedirected = "redirected"
	// It stops the reply, and is answered next
	TakenStopping = "stopping"
)

// Session status for its chat
type Standing struct {
	// The answering model, by the model name that the session uses
	Model string
	// Tokens in the session context and the model context window, zero when unknown
	Used, Window int64
}

// A reply tool call reported to a chat twice: once when it starts and once when it ends
type Call struct {
	// Call ID, the same at the start and at the end
	ID string
	// Tool name. The host looks it up among its tools to get the title a user reads
	Tool string
	// The JSON arguments the model passed to the tool, reported at the start
	Arguments string
	// The call ended, and it failed
	Ended, Failed bool
}

// A registrant that answers presses on its own buttons in profile chats, for example a plugin that posts a choice through Connection.
// When a button carries data the host does not handle, the press goes to the registrant with a matching data prefix, from someone the
// profile admits in that chat, and the chat session never learns about it
type Actions interface {
	// Data prefix for each button the registrant answers, for example "inbox:"
	Actions() []string
	// Answers a press on one of its buttons right away. The returned text goes only to the user who pressed, where the app waits for an
	// answer to a press, and empty text sends nothing. An error reaches that user the same way
	Act(ctx context.Context, action Action) (string, error)
}

// A press on a registrant button, with its origin and the connection that answers it
type Action struct {
	// The profile answering the chat where the press happened, and the app
	Profile, App string
	Chat         Chat
	// Who pressed
	From Person
	// The button data, the message under which the button sits, and the details the app needs to answer the press
	Press Press
	// The connection that delivered the press. Its abilities answer the press in the chat: Send posts there, an Editor changes the
	// message under the button, for example to show what was picked, and a Deleter removes that message
	Connection Connection
}

// A risky command or action waiting for the user's answer
type Approval struct {
	ID string
	// What would run or change, and what it was flagged as
	Command, Reason string
	// Heading for a prompt that is not a command approval. Empty means the usual heading
	Title string
	// Answers it takes, each with the words shown for it, deny last
	Choices []Choice
	// When it stops waiting and counts as denied
	Deadline time.Time
}

// One choice in an approval prompt
type Choice struct {
	Value, Label string
}

// A set of questions for the user, asked together
type Questions struct {
	ID        string
	Questions []Question
	// Who asks, in words a user reads, for example the extension Foo. Empty for the agent
	From string
}

// One question, with the choices to pick from when it has any
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
	// Only one of its choices answers it, like the questions a command asks. When the user writes anything else, that is a regular
	// message and the question stops waiting
	Closed bool
}

type Registry struct {
	registrants []Registrant
	// The gateway that nests this registry, or nil when this is the host registry itself
	host *Gateway
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// The gateway that nests this registry. Plugins reach the profile connections through it
func (r *Registry) Host() *Gateway {
	return r.host
}

// Every registrant, with the registrants from nested registries in their place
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

// Chat apps for the profile in the settings, in registration order. When two apps share a name, the first wins
func (r *Registry) Platforms(cfg *config.Config) []Platform {
	var out []Platform
	for _, registrant := range r.all() {
		for _, platform := range registrant.Platforms(cfg) {
			if !slices.ContainsFunc(out, func(p Platform) bool { return p.Name == platform.Name }) {
				out = append(out, platform)
			}
		}
	}
	return out
}

// The chat apps for the profile in the settings as choices, each valued by the source name that its sessions record. The list is read
// each time the choices are requested
func (r *Registry) Options(cfg *config.Config) func() []config.Option {
	return func() []config.Option {
		var out []config.Option
		for _, platform := range r.Platforms(cfg) {
			out = append(out, config.Option{Value: platform.Name, Title: platform.Title, About: platform.About})
		}
		return out
	}
}

// The chat app with the given name for the profile in the settings, matched in any case. False when the profile has no such app
func (r *Registry) Platform(cfg *config.Config, name string) (Platform, bool) {
	for _, platform := range r.Platforms(cfg) {
		if strings.EqualFold(platform.Name, strings.TrimSpace(name)) {
			return platform, true
		}
	}
	return Platform{}, false
}

// First registrant with the capability, looked for in nested registries too
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// The registrant that answers a button with this data: the first registrant with a matching data prefix, nested registries included.
// False when no registrant matches
func (r *Registry) actor(data string) (Actions, bool) {
	for _, registrant := range r.all() {
		actions, ok := registrant.(Actions)
		if ok && slices.ContainsFunc(actions.Actions(), func(start string) bool { return start != "" && strings.HasPrefix(data, start) }) {
			return actions, true
		}
	}
	return nil, false
}

// Closes every registrant that holds something open, the last registered first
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
	ErrNoAgent = errors.New("Sessions are unavailable here, so chat apps are not answered.")
	// A send to an app the profile has no live connection to, which a delivery tries again later
	ErrOffline = errors.New("The chat app is not connected now.")
)

// The chat apps for every profile this icebath runs: one connection per profile and app, kept while this icebath runs the profile
// schedules, the session each chat talks to, and everything that goes back to the chats
type Gateway struct {
	Registry
	config   *config.Config
	runner   *runner.Runner
	sessions *sessions.Registry
	access   *access.Access
	// Tools with guards that stop files such as credential stores from being read and sent to a chat
	guard *tools.Registry
	// Where each profile runs commands, which decides how a sandbox sees the files kept for it. Nil when every path stays unchanged
	terminal *terminal.Terminal
	// Session runs, which a messaging tool queries. Nil when nothing runs sessions (directory.go)
	runs runs
	// Hooks that hear app events besides messages, for example reactions, and the server commands that an app with a command menu
	// lists (events.go)
	hooks    *hooks.Hooks
	commands *slash.Registry
	// The language a chat speaks, used for its session settings and for what the user is shown. Nil until the languages host provides
	// it (language.go)
	speak func(cfg *config.Config, told ...string) *lang.Language

	mu *memlock.Lock
	// Connections by profile and app, each kept until the profile is released, the app is turned off or its settings change, and the
	// counts of connects and drops for each in this process
	links   map[linkKey]*Link
	tallies map[linkKey]tally
	// Chats by profile, app and key, each with the session it talks to and the session updates it already got
	routes map[string]*route
	// Moves of sessions to another profile this process heard of, so a chat that read its session while one ran reads it again (moved.go)
	moves int
	// Sessions followed now, by ID
	follows map[string]*follow
	// Recent messages in group chats, by chat, and the connections with kept chats that were already read (context.go)
	places   map[string]*place
	listened map[linkKey]bool
	// Reading replies aloud: the setting for each chat, by connection, and what people said lately in rooms (voice.go)
	voiced  map[linkKey]map[string]string
	uttered map[string][]utterance
	// Voice messages people left in chats without calling the bot, by chat and person, until they call it by name with nothing else
	// (voice.go)
	parked map[string][]parkedVoice
	// Serializes writes to the profile tool call logs, and the open log files by path after the first write (trail.go)
	logging sync.Mutex
	trails  map[string]*logx.File
	// Verdicts on file bytes for sending to a chat, by path and settled file version, and the lock that guards them (files.go)
	looked  map[string]string
	looking sync.Mutex
	// Copies of local files in transit, by path, with the number of sends in this process using each copy. Copying guards both
	// (files.go)
	copiesHeld map[string]int
	copying    sync.Mutex
	// The chat app service runs. Without it no connection is made. Read and set while holding mu
	up     bool
	ctx    context.Context
	cancel context.CancelFunc
	// Background work for chats. Close waits until it finishes
	group sync.WaitGroup
	// Chat messages held while icebath is paused, and the chats notified about each pause (paused.go)
	paused paused
}

// A profile connection to an app, keyed by both
type linkKey struct {
	profile, platform string
}

// Builds the chat app host. The runner host decides which profiles this icebath runs. Sessions decides where chats are stored. Guard
// supplies tools with guards that decide which files may be read. The access engine decides who may write, and the chat apps page lists
// the settings every app shares. The terminal decides how a sandbox sees the files kept for it. Events supplies hooks that hear app events
// besides messages. Commands supplies the server commands that apps with command menus list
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

// Adds a registrant. A registry nested in the host reaches the host through Host
func (g *Gateway) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}

// The agent that answers in chats, false when nothing runs sessions here
func (g *Gateway) agent() (Agent, bool) {
	return capability[Agent](&g.Registry)
}

// The registered speech engine that turns speech into text and text into speech for the chats, false when none is registered
func (g *Gateway) speech() (Speech, bool) {
	return capability[Speech](&g.Registry)
}

// Settings for the named profile, or for the profile in use when the name is empty
func (g *Gateway) settings(profile string) *config.Config {
	if profile == "" {
		return g.config
	}
	return g.config.In(profile)
}

// The session store for the profile in the settings
func (g *Gateway) store(cfg *config.Config) (sessions.Store, error) {
	return g.sessions.Of(cfg)
}

// Whether the profile in the settings has the app turned on and has everything it needs to connect. An app that needs settings is on by
// default, so it connects as soon as they are filled in, and an app declared Off waits until the user turns it on
func Wanted(cfg *config.Config, platform Platform) bool {
	return cfg.GetBool(gatewayconfig.Enabled(platform.Name)) && (platform.Ready == nil || platform.Ready(cfg))
}

// Whether the user turned the app on in the profile settings, through its setting, its variable or an administrator pin. An app that is
// only on by default and lacks settings is simply not set up, and no report counts it as waiting for the user
func Chosen(cfg *config.Config, platform Platform) bool {
	key := gatewayconfig.Enabled(platform.Name)
	return cfg.GetBool(key) && cfg.Configured(key)
}

// Calls each for every chat app in the profile settings, with the app title and whether the profile has the app turned on with
// everything it needs to connect
func (g *Gateway) Apps(cfg *config.Config, each func(title string, set bool)) {
	for _, platform := range g.Platforms(cfg) {
		each(platform.Title, Wanted(cfg, platform))
	}
}

// Chat apps in the profile settings in the form the access engine uses: each app with its access shape, and whether the profile has the
// app turned on with everything it needs to connect
func (g *Gateway) Access(cfg *config.Config) []access.App {
	var apps []access.App
	for _, platform := range g.Platforms(cfg) {
		apps = append(apps, access.App{Name: platform.Name, Title: platform.Title, Shape: platform.Access, On: Wanted(cfg, platform)})
	}
	return apps
}

// The apps as session sources, by the source names their sessions record
func (g *Gateway) Sources() []runner.Source {
	var out []runner.Source
	for _, platform := range g.Platforms(g.config) {
		out = append(out, runner.Source{Name: platform.Name, Title: platform.Title})
	}
	return out
}

// Starts background work for chats. Close waits until it finishes
func (g *Gateway) background(work func()) {
	g.group.Add(1)
	go func() {
		defer g.group.Done()
		work()
	}()
}

// Ends every connection and every session follower for their chats, waiting a while for their unfinished work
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
