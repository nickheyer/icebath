// Package gateway is the host of the chat apps a profile answers people on, such as Telegram or Slack: the apps plugins register, the
// connection each profile keeps to every app it set up, what comes of the messages people write there, and how replies and the results of
// runs go back to their chats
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
)

// A chat app icebath answers people on
type Platform struct {
	// Name the sessions of its chats record as their source and its settings sit under, such as telegram, and what a user calls the app
	Name, Title string
	// What it is, a phrase for a person
	About string
	// Most one message there holds as Measure counts it, the characters of its text when nil. No limit when zero
	Limit   int
	Measure func(text string) int
	// The same as the settings of a profile have it, for an app whose limit is a setting. Limit for every profile when nil
	LimitOf func(cfg *config.Config) int
	// Writes the Markdown of a reply the way the app shows it, such as its own markup or plain text. As it is when nil, but for a line
	// of small type, which becomes a plain line (markup.Native)
	Render func(markdown string) string
	// People can press choices under its messages, so a prompt offers its answers as buttons rather than as commands to write
	Buttons bool
	// Most buttons one message there carries, no limit when zero: a question with more choices lists them in a menu where the app has
	// Lists, otherwise numbers each in the text for an answer by its number
	MostButtons int
	// LongestLabel is the most characters a button or a list choice shows there. A question with a longer choice numbers every choice in
	// the text, so no choice is cut. It is zero when the app has no label limit.
	LongestLabel int
	// People can pick one of a list of choices that opens under a message, such as a select menu, which Outgoing.List fills
	Lists bool
	// The same three as the settings of a profile have them, for an app that draws choices for some profiles alone, such as one whose
	// server must reach this icebath to tell of a press; Buttons, MostButtons and Lists for every profile when nil
	ChoicesOf func(cfg *config.Config) (buttons bool, most int, lists bool)
	// Most images one message there carries, which the app shows together, such as an album: the images of a reply go so many to a
	// message, each other file in a message of its own. Every file goes alone when zero or one
	MostFiles int
	// In a chat of one person, the user's sessions are the chat's whatever thread of it, or none, they were written in, as topics of a
	// Telegram chat are: /resume in any thread lists and takes up any of them no other chat talks to. Each thread keeps its own when false
	SharedThreads bool
	// Nobody hears a recording there, as the app carries text alone or its chats are with programs: no reply is read aloud into a file
	// for it, whatever the profile or the chat asks
	Soundless bool
	// How the name of a file the app plays as a voice message ends, such as ogg for Opus in Ogg, m4a or amr: a voice message of another
	// kind is made into one of this kind before it is sent, where the profile's speech can make it. Empty for an app that plays sound of
	// any kind as a voice message, or that has no voice messages
	VoiceFormat string
	// The longest voice message the app plays, none when zero: a longer recording is left the kind it is, which the app shows as it
	// shows other sound
	VoiceLongest time.Duration
	// What the agent is told of writing there: how the app shows text and what becomes of the files a reply names
	Hint string
	// The same as the settings of a profile have it, for an app whose hint depends on them. Hint for every profile when nil
	HintOf func(cfg *config.Config) string
	// The chat an address names, for an app whose chats have a colon in their ids, where an address can't be cut at its first colon to
	// tell the chat from the thread. nil for an app whose address is cut there
	Address func(address string) Chat
	// What of access the app has, which decides the settings of who may write there
	Access access.Shape
	// Whether the settings of the profile hold what the app needs to connect, such as its bot's token
	Ready func(cfg *config.Config) bool
	// Connects the profile's account on the app. The messages that arrive are handed to the link until the connection is closed, and a
	// connection that falls and does not come back on its own says so to the link
	Connect func(ctx context.Context, link *Link) (Connection, error)
	// The app's own sign-in at its provider as the settings of the profile hold it, which another feature of the same organisation
	// shares rather than keeping a second one, such as the app registration of Teams that Microsoft Graph takes. nil for an app with none
	SignIn func(cfg *config.Config) (SignIn, bool)
}

// An app's sign-in at its provider: the provider, such as microsoft, the organisation it is registered in, its client id and secret, and
// the address it signs in at
type SignIn struct {
	Provider, Tenant, Client, Secret, Login string
}

// The sign-in at the provider of the first app of the profile that has one set, and that app's title. false for none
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

// What the agent is told of writing on the app, as the settings of the profile have it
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

// Most one message of the app holds for the profile of the settings, no limit when zero
func (p Platform) limit(cfg *config.Config) int {
	if p.LimitOf != nil {
		return p.LimitOf(cfg)
	}
	return p.Limit
}

// Whether people can press choices under its messages, the most one message carries and whether they can pick from lists, as the profile
// of the settings has them
func (p Platform) choices(cfg *config.Config) (buttons bool, most int, lists bool) {
	if p.ChoicesOf != nil {
		return p.ChoicesOf(cfg)
	}
	return p.Buttons, p.MostButtons, p.Lists
}

// The files of a reply in the messages they go in: the images together, as many to a message as the app carries, in the place of the
// first of them, and each other file, a voice message, a sticker or an animation among them, in a message of its own, in its place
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

// Characters of the text as the app counts them toward its limit
func (p Platform) measure(text string) int {
	if p.Measure != nil {
		return p.Measure(text)
	}
	return len([]rune(text))
}

// The Markdown as the app shows it
func (p Platform) render(markdown string) string {
	if p.Render != nil {
		return p.Render(markdown)
	}
	// An app that takes Markdown as it is gets it so, but for a line of small type, which no such app is known to show
	return markup.Render(markdown, markup.Native)
}

type Registrant interface {
	// Chat apps the registrant connects for the profile of the settings, such as those the extensions it installed bring besides the ones
	// every profile has
	Platforms(cfg *config.Config) []Platform
}

// What answers the people who write in chats, the agent, as the host sees it. The registrant that runs sessions says so by having this
// too, and brings no chat apps of its own
type Agent interface {
	// Sends what a user wrote into the session: a command of the server runs, anything else waits its turn as the next message read
	Send(ctx context.Context, session string, said Said) error
	// Tells what the session does from now on, in order, on a channel closed once the context ends, the agent lets go of the session or
	// the listener falls too far behind. A session the agent does not hold is taken up when hold says so, and is otherwise not followed,
	// as it then does nothing to tell of: nil
	Follow(ctx context.Context, session string, hold bool) (<-chan Event, error)
	// Stops the reply running in the session
	Stop(ctx context.Context, session string) error
	// Answers the approval prompt of the id with one of the choices it takes, deny among them
	Approve(ctx context.Context, session, id, choice string) error
	// Answers one question of the set the agent asked: the choices picked or the text typed, none for a question skipped
	Answer(ctx context.Context, session, set, question string, values []string) error
	// Ends the session a chat leaves for the next, for the reason given: its reply stops, its hooks hear of the end, and what they have to
	// say is told in the next
	Leave(ctx context.Context, left, next, reason string) error
	// Has the session follow what the rules of its chat say from now on, each part replacing what the rules said before
	Tune(ctx context.Context, session string, tuning Tuning) error
	// Takes back the message a user sent the session under the id their chat app knows it by: one the agent has yet to read is never
	// read, and what the session keeps of one it read is replaced by a line saying it was taken back. Reworded names lines the session
	// was shown of the message as part of other messages, each with what takes its place there
	Retract(ctx context.Context, session, id string, reworded map[string]string) error
	// Takes the session up in this process, refused with *sessions.Elsewhere while another icebath runs it
	Hold(ctx context.Context, session string) error
	// Lets go of the session this process runs once the command running in it has told its note, so another icebath may take it up
	Release(ctx context.Context, session string) error
	// Lets go of the session this process runs now, so it is usable wherever a user opens it. Nothing for a session not run here
	Drop(ctx context.Context, session string) error
}

// What turns speech into text and text into speech for the chats, as the host sees it. The registrant that has speech says so by having
// this too: the words of what people say, and replies read aloud
type Speech interface {
	// The words of the recording in the file, none when nothing was said in it. Live says it was heard in a room rather than sent, where
	// what a recognizer makes of silence reads as nothing said
	Transcribe(ctx context.Context, cfg *config.Config, path string, live bool) (string, error)
	// How long the recording in the file lasts, false when that can't be told
	Length(ctx context.Context, cfg *config.Config, path string) (time.Duration, bool)
	// Whether the voice of the profile can read aloud now
	Speaks(cfg *config.Config) bool
	// The text read aloud into files of the kind the app takes, voice messages where it has them
	Speak(ctx context.Context, cfg *config.Config, platform, text string) ([]File, error)
	// Reads a reply aloud while it is written, into what a connection plays
	Read(ctx context.Context, cfg *config.Config, platform string, into Talk) Reading
	// The recording in the file as a file of the kind an app plays as a voice message, the kind named by how such a file ends: the file
	// itself when it holds that already, otherwise one made of it, which is the caller's to delete. False where none can be made
	Voiced(ctx context.Context, cfg *config.Config, path, format string) (string, bool)
}

// What the rules of a chat ask of the session the chat talks to
type Tuning struct {
	// What the agent is told there on top of what every session is told, empty for nothing more
	Instructions string
	// Skills the session loads, none for those of any session
	Skills []string
	// The provider and the model that answer there, either empty for the one new sessions use. A model the user picks in the chat
	// afterwards holds until the rules name another
	Provider, Model string
	// Writable lists the folders the session changes without asking, besides its own folder.
	Writable []string
}

// What a user wrote, as the agent is sent it
type Said struct {
	Text string
	// Id the chat app knows the message by, which the agent finds it by once the user takes it back there
	ID string
	// Chat app it was written in, by its name, which takes the session up as its own when another surface had it, such as the terminal app
	// a person went on in after the session was handed here
	Platform string
	// Files of this computer the message carried, which the agent reads with its tools. Images among them are shown to the model
	Files []File
	// Commands the chat answers itself, which the answer to a mistyped command names among the nearest and what lists the commands, such
	// as /help, lists with the server's
	Known []Command
	// The commands the user may run in the chat, by name without the slash, where the profile limits theirs: what lists the commands,
	// such as /help, lists these alone. Nil where they may run every one
	Commands []string
	// A message that arrives within this long of the reply beginning waits for the reply to end where the session's settings would have
	// it stop the reply: the second of two messages sent in a row is no reason to drop what the first began
	Grace time.Duration
	// The user said it aloud, in a voice message or in a room, and said it over a reply that was being read aloud to them
	Spoken, Cut bool
	// It can wait: a session at work takes it up once that work ended, whatever its settings do with a message that arrives meanwhile,
	// and one that says what a message already waiting says adds nothing to it
	Waits bool
	// It is a note the agent is told with its next reply, which starts none itself, such as a reaction a person put on a reply
	Note bool
}

// One thing a session does that its chat hears of. Each event holds one of these, but for what comes with another: the tool calls and
// the thinking of a message the agent wrote, whether a notice is a warning, the tip that comes with what became of a message, and how
// far the reply got
type Event struct {
	// A message the agent wrote, as it was stored: its id in the session's transcript, its text, and whether the reply goes on after it,
	// the agent having called tools with it
	Message int64
	Text    string
	Interim bool
	// Text the reply being written grew by, and whether what was written of it so far was dropped first
	Delta   string
	Restart bool
	// Something the user is told beside the reply, such as what a command did or why a reply failed. Cut says it tells of a reply that
	// was stopped before its end, so what is still being read aloud of it stops too, and Failed that it tells why the reply failed, so
	// the message it answers is marked as failed where the app marks messages
	Notice string
	Cut    bool
	Failed bool
	// The notice is short, such as what a command did or that a reply was stopped, and is taken back once Notice lifetime passed, on an
	// app that takes messages back
	Short bool
	// The agent started on a reply, or ended one
	Busy, Idle bool
	// What the agent does besides writing, such as the tool it runs, as a line a user reads
	Activity string
	// Session the chat goes on in from now on, a compression having continued it there
	Continued string
	// Approval prompts waiting for the user, oldest first, when they changed: none once nothing waits
	Approvals []Approval
	Prompted  bool
	// Questions the agent waits on the user for, nil once none wait, when they changed
	Questions *Questions
	Asked     bool
	// Tool calls that started or ended: those a message of the agent makes, which start with it, or the one whose result came back. The
	// session's transcript read out as it is followed tells those of earlier replies too
	Calls []Call
	// What the model thought before the message, or before the tool calls of an event with no message, which comes with them
	Reasoning string
	// How the session stands, when that changed
	Standing *Standing
	// What became of a message the user sent while the agent worked on a reply: TakenQueued, TakenSteered or TakenStopping. And what
	// the agent tells a person the first time, such as how its own command changes what becomes of such a message, empty for nothing
	Taken string
	Tip   string
	// How far the reply under way got: the model calls it made and the most it may make, zero for no limit. And the model its last call
	// asked for with the one the provider said served it, empty where it named none. They come with the messages and tool calls of the
	// reply and with what became of a message sent meanwhile
	Step, Steps   int
	Model, Served string
	// The notice is a warning of the agent's, such as a fallback model in use or why a reply failed, which an app's settings may keep out
	// of its chats
	Warning bool
	// The line that closes the reply that ended, with the end of a reply: what its tool calls did, how long it took, its tokens and its cost;
	// empty for none. A chat is told it where the app's settings ask
	Summary string
}

// What became of a message sent while the agent worked on a reply
const (
	// It waits for the reply to end
	TakenQueued = "queued"
	// The agent reads it at the next step of the reply
	TakenSteered = "steered"
	// It stops the reply, and is answered next
	TakenStopping = "stopping"
)

// How a session stands, as its chat hears of it
type Standing struct {
	// The model that answers, as the session names it
	Model string
	// Tokens of the session's context and the most its model takes, zero when not known
	Used, Window int64
}

// A tool call of a reply as a chat hears of it: once as it starts and once more as it ends
type Call struct {
	// Id of the call, the same at its start and at its end
	ID string
	// Name of the tool, by which the tools the host knows give the title a user reads
	Tool string
	// What the model called the tool with, as JSON, told at the start
	Arguments string
	// The call ended, and it failed
	Ended, Failed bool
}

// A registrant that answers the buttons it has the chats of the profiles show, such as a plugin that posts a choice through Connection:
// the press of a button whose data is none of the host's own reaches the registrant whose start of data it begins with, from someone the
// profile lets in there, and the chat's session never hears of it
type Actions interface {
	// What the data of each button the registrant answers starts with, such as "inbox:"
	Actions() []string
	// Answers the press of one of its buttons, at once, with what the one who pressed is told alone where the app waits for an answer to
	// a press, empty for nothing. An error is told to them the same way
	Act(ctx context.Context, action Action) (string, error)
}

// The press of a button of a registrant, with where it came from and what it is answered through
type Action struct {
	// Profile that answers the chat the press came from, and the app
	Profile, App string
	Chat         Chat
	// Who pressed
	From Person
	// What the button carries, the message it sits under and what the app needs to answer the press
	Press Press
	// Connection the press came through, whose abilities answer it in the chat: Send posts there, an Editor changes the message the
	// button sits under, such as to say what was picked, a Deleter takes that message away
	Connection Connection
}

// A risky command or action waiting for the user's answer
type Approval struct {
	ID string
	// What would run or change, and what it was flagged as
	Command, Reason string
	// Heading of a prompt that is no approval of a command, empty for the usual one
	Title string
	// Answers it takes, each with the words shown for it, deny last
	Choices []Choice
	// When it stops waiting and counts as denied
	Deadline time.Time
}

// One answer of an approval prompt
type Choice struct {
	Value, Label string
}

// Questions the agent asks the user at once
type Questions struct {
	ID        string
	Questions []Question
	// Who asks, as a user reads it, such as the extension Foo. Empty for the agent
	From string
}

// One question, with the choices to pick from when it has any
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
	// Only one of its choices answers it, as with what a command asks: anything else the user writes is a message like any other, and
	// the question waits no more
	Closed bool
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Gateway
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the connections of the profiles
func (r *Registry) Host() *Gateway {
	return r.host
}

// Every registrant, those of nested registries in their place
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

// Chat apps of the profile of the settings in the order they were registered, the first of a name winning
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

// The chat apps of the profile of the settings as choices, each by the name its sessions record as their source, read as the choices
// are asked for
func (r *Registry) Options(cfg *config.Config) func() []config.Option {
	return func() []config.Option {
		var out []config.Option
		for _, platform := range r.Platforms(cfg) {
			out = append(out, config.Option{Value: platform.Name, Title: platform.Title, About: platform.About})
		}
		return out
	}
}

// Chat app of the profile of the settings by its name in any case, false when the profile has none of it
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

// The registrant that answers the button whose data this is, the first whose start of data it begins with, looked for in nested
// registries too. false for none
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

// The chat apps of every profile this icebath runs: one connection per profile and app, kept while the profile's schedules are this
// icebath's to run, the session each chat talks to, and what goes back to the chats
type Gateway struct {
	Registry
	config   *config.Config
	runner   *runner.Runner
	sessions *sessions.Registry
	access   *access.Access
	// Tools whose guards keep files such as credential stores from being read to be sent to a chat
	guard *tools.Registry
	// Where the commands of each profile run, which says how a sandbox sees the files kept for it. nil where every path is as it is
	terminal *terminal.Terminal
	// The runs of sessions, as a tool that sends messages asks of them. nil where nothing runs sessions (directory.go)
	runs runs
	// Hooks that hear what the apps tell beside messages, such as reactions, and the commands of the server, which an app with a menu
	// of commands lists (events.go)
	hooks    *hooks.Hooks
	commands *slash.Registry
	// The language a chat speaks for the settings of its session and what is told of the user. nil until the languages host hands it
	// over (language.go)
	speak func(cfg *config.Config, told ...string) *lang.Language

	mu sync.Mutex
	// Connections by profile and app, each kept until its profile is let go, its app turned off or its settings change, and how often each
	// connected and fell in this process
	links   map[linkKey]*Link
	tallies map[linkKey]tally
	// Chats by profile, app and key, each with the session it talks to and what of that session it was sent
	routes map[string]*route
	// Sessions followed now, by id
	follows map[string]*follow
	// What was said in the chats of several people, by chat, and the connections whose kept chats were read (context.go)
	places   map[string]*place
	listened map[linkKey]bool
	// How the chats of each connection have their replies read aloud, by chat, and what people said lately in rooms (voice.go)
	voiced  map[linkKey]map[string]string
	uttered map[string][]utterance
	// Voice messages people left in chats without calling the bot, by chat and person, until they call it by name alone (voice.go)
	parked map[string][]parkedVoice
	// One call at a time is written to the logs of tool calls of the profiles, each kept open by its path once written to (trail.go)
	logging sync.Mutex
	trails  map[string]*logx.File
	// What the bytes of files said of sending them to a chat, by the path and settled version of the file, and what guards that (files.go)
	looked  map[string]string
	looking sync.Mutex
	// Copies of files of this computer being sent on, by path, with how many sends of this process hold each, and what guards that
	// (files.go)
	copiesHeld map[string]int
	copying    sync.Mutex
	// The service of the chat apps runs, without which no connection is made. Read and set holding mu
	up     bool
	ctx    context.Context
	cancel context.CancelFunc
	// Work started for chats that Close waits for
	group sync.WaitGroup
	// What holds the messages of the chats while icebath is paused, and the chats told of each stop (paused.go)
	paused paused
}

// A profile's connection to an app is named by both
type linkKey struct {
	profile, platform string
}

// Makes the host of the chat apps on the runner host that says which profiles this icebath runs, the session stores chats are kept in,
// the tools whose guards say which files may be read, the engine that decides who may write, whose settings every app shares are listed
// on the page of the apps, the terminal that says how a sandbox sees the files kept for it, the hooks that hear what the apps tell beside
// messages, and the commands of the server, which apps with menus of commands list
func New(cfg *config.Config, host *runner.Runner, stores *sessions.Registry, guard *tools.Registry, engine *access.Access,
	sandboxes *terminal.Terminal, events *hooks.Hooks, commands *slash.Registry) *Gateway {
	g := &Gateway{config: cfg, runner: host, sessions: stores, guard: guard, access: engine, terminal: sandboxes, hooks: events,
		commands: commands, links: map[linkKey]*Link{}, tallies: map[linkKey]tally{}, routes: map[string]*route{},
		follows: map[string]*follow{}}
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

// What turns speech into text and text into speech for the chats, false when nothing registered does
func (g *Gateway) speech() (Speech, bool) {
	return capability[Speech](&g.Registry)
}

// Settings of the profile, the one in use for none
func (g *Gateway) settings(profile string) *config.Config {
	if profile == "" {
		return g.config
	}
	return g.config.In(profile)
}

// The session store of the settings
func (g *Gateway) store(cfg *config.Config) (sessions.Store, error) {
	return g.sessions.Of(cfg)
}

// Wanted reports whether the profile has the app turned on and ready to connect.
// Apps with credentials configured auto-connect unless explicitly disabled; unconfigured or opt-in (zero-config) apps stay off until enabled.
func Wanted(cfg *config.Config, platform Platform) bool {
	if platform.Ready != nil && !platform.Ready(cfg) {
		return false
	}
	if cfg.GetBool(gatewayconfig.Enabled(platform.Name)) {
		return true
	}
	if gatewayconfig.OptIn(platform.Name) {
		return false
	}
	return platform.Ready != nil && !cfg.Configured(gatewayconfig.Enabled(platform.Name))
}

// Whether the profile of the settings has the app turned on and set up to connect
func (g *Gateway) wanted(cfg *config.Config, platform Platform) bool {
	return Wanted(cfg, platform)
}

// Calls each for every chat app of the profile of the settings, with what a user calls the app and whether the profile has it turned
// on with all it needs to connect
func (g *Gateway) Apps(cfg *config.Config, each func(title string, set bool)) {
	for _, platform := range g.Platforms(cfg) {
		each(platform.Title, g.wanted(cfg, platform))
	}
}

// Chat apps of the profile of the settings as the engine that decides who may write names them: what of access each has, and whether
// the profile has it turned on with all it needs to connect
func (g *Gateway) Access(cfg *config.Config) []access.App {
	var apps []access.App
	for _, platform := range g.Platforms(cfg) {
		apps = append(apps, access.App{Name: platform.Name, Title: platform.Title, Shape: platform.Access, On: g.wanted(cfg, platform)})
	}
	return apps
}

// The apps are sources of sessions, by the names their sessions record
func (g *Gateway) Sources() []runner.Source {
	var out []runner.Source
	for _, platform := range g.Platforms(g.config) {
		out = append(out, runner.Source{Name: platform.Name, Title: platform.Title})
	}
	return out
}

// Starts the work done in the background for chats, which Close waits for
func (g *Gateway) background(work func()) {
	g.group.Add(1)
	go func() {
		defer g.group.Done()
		work()
	}()
}

// Ends every connection and what follows the sessions of their chats, waiting a while for what they have under way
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
