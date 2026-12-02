package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/references"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

type Agent struct {
	ctx    context.Context
	cancel context.CancelFunc

	config      *config.Config
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	models      *models.Registry
	tools       *tools.Registry
	sessions    *sessions.Registry
	slash       *slash.Registry
	auxiliary   *auxiliary.Registry
	prompts     *prompt.Registry
	// What decides whether risky commands and actions go ahead, and the prompts waiting for the user
	approvals *approvals.Approvals
	// Host of the runs nobody types into, which /bg starts its background tasks through
	runner *runs.Runner
	// Search backends, whose active one a provider's own search can stand in for
	web *web.Registry
	// Skills of the profiles, which the prompts list and whose changes the turns are told of
	skills *skills.Registry
	// Compressions running now over every session
	slots chan struct{}
	// Shells of the sessions, whose sandboxes see the files of the profile's caches at their own paths
	terminal *terminal.Terminal
	// Profiles whose old saved tool results were swept in this process
	swept map[string]bool
	// Context engines that keep each session within its model's window
	contexts *contexts.Contexts
	// What helper model calls learned, shared by every session
	learned *auxiliary.State
	// Process this server serves sessions as, and the turns running now
	life *agentLife
	// Git worktrees subagents work in apart from their parent's checkout
	worktrees *worktrees.Worktrees
	// Named groups of folders the sessions' folders lie in, which their status names; nil where no host keeps them
	projects *projects.Projects
	// Backends that route each task of delegate_task to where its subagent runs
	delegation *delegation.Registry
	// Subagents running in this process, and the background delegations told to their sessions as they end
	tree  *spawnTree
	async *delegations
	// Kept spawn trees as their list shows them, by the file each was read from (subagents.go)
	listings treeListings
	// Retries sessions armed for the login they are held to to reset
	waits loginWaits
	// Lifecycle hook points the turns fire, which plugins and the user's shell hooks set callbacks on
	hooks *hooks.Hooks
	// Chat apps of the profiles, which say who wrote the message a turn of a chat answers; nil until they are handed over
	chats *gateway.Registry
	// What saves the trajectory of a session as each of its replies ends, while the settings say so
	trajectories *trajectories.Trajectories
	// What counts the tokens of a session's requests with its model's own tokenizer; nil until it is handed over
	tokenizers *tokenizers.Tokenizers
	// What attaches what the @ references of a person's message name; nil until it is handed over
	references *references.References
	// Sessions whose on_session_finalize hooks ran, which their end tells no more; and the pre_command hooks of each session waiting their
	// turn
	ended    map[string]bool
	commands map[string]*observing
	// What the person sent sessions closed before the agent read it, by session, which waits in the queue once the session is held again
	left map[string][]queued
	// What hears of what the agent does on its own in its sessions as it happens, such as what measures the agent (told.go)
	hearing hearing
	// Sessions that wait for a failing provider now (ladder.go)
	outages outages
	// Whether each model takes the images of a message as they are, as last found out (attach.go)
	seeing seeing
	// Why the replies of a profile may not start while icebath is paused; nil until the emergency stop is handed over (pause.go)
	pausing atomic.Pointer[func(profile string) string]

	mu      sync.Mutex
	runs    map[string]*run
	working sync.WaitGroup
	// Notes told the agent with the next reply of each session, which start none, such as reactions people put on replies (reacted.go)
	nextNotes map[string][]string
}

type run struct {
	// Session the run serves, which a compression that continued the conversation in a new session moves on
	session atomic.Pointer[string]

	mu       sync.Mutex
	watchers map[chan *agentv1.WatchResponse]struct{}
	queue    []queued
	// Why what waits in the queue is held out of line, empty while it goes in its turn; and the provider whose login ran out that it waits on,
	// empty for a hold of another reason
	held, heldOn string
	// Last number given in the order of what the queue and the steering hold
	seq   int
	again bool
	busy  bool
	// When the reply running began
	began time.Time
	stop  context.CancelFunc
	// Why the reply running was stopped from outside, as agent_loop_stopped names it, empty while nothing stopped it; and the turn the
	// stop ended, as it ended (stopped.go)
	halt      string
	severed   hooks.Turn
	text      strings.Builder
	reasoning strings.Builder
	// Model calls the turn running made so far and the most it may make, zero for no limit; the model its last call asked for and the
	// one the provider said served it, empty where it named none (turn.go), which a chat shows
	step, steps   int
	asked, served string
	// Questions the clarify tool waits on the user for, and where their outcome goes once settled
	questions *agentv1.Questions
	settled   chan string
	// What a command typed bare in a chat app does with the answer to the question it asked there in place of a list, which waits as the
	// questions above with no outcome to settle; nil while the questions are the clarify tool's (picks.go)
	picked func(ctx context.Context, answer string) (string, error)
	// Profile the session runs on, whose providers, accounts and settings it uses
	profile  string
	provider string
	model    string
	effort   string
	// Notices of the session, kept so a watcher that comes later, the first one of a new session included, still sees them
	notices []notice
	// Events that change the transcript the windows show, published so far: a window that read the transcript outside the lock knows by
	// it whether what it read still stands
	written uint64
	// Size of its context as last worked out, with what it was worked out from (phases.go)
	sized sizing
	// System prompt of the session, built on its first turn and kept until what it was made for changes
	system *system
	// What the sections of its prompt keep for the life of the session, such as the workspace snapshot
	kept map[string]string
	// The user sent a message while the reply ran, for a long running tool to hand its work to the background
	yield atomic.Bool
	// Windows watching the session, admissions of its queued messages and when it is closed
	life runLife
	// The session answers one query of a one-shot run, so it waits for its background work before it ends
	oneshot bool
	// The client of the last message waits for its turn alone, as a query run of the command line does: nobody answers the turn's prompts and
	// nothing is left to tell the session after it
	finite atomic.Bool
	// Shell of the session's client, as the session froze it from its first message; nil when it was sent none
	client *tools.Client
	// Settings the session runs with over its profile's, such as what a launch of the command line asked of it, and the skills its prompt
	// loads; nil for none
	overrides *sessions.Overrides
	skills    []string
	// What a run asks of the turn running, in a session it did not make, which that turn's settings and prompt take; nil for none
	wants *wants
	// Files the writes of the turn running landed in, which verify on stop asks about before it ends
	edited []string
	// Edits of files that failed in the turn running and were not made good since, which its reply is footed with (unmade.go); nil outside
	// a turn
	unmade *footer.Record
	// What the session's own model calls took since its last reply was stored, which the next reply of the agent carries (spent.go)
	owing *sessionsv1.Usage
	// Model of the fallback chain the session runs on while its main one fails, nil while it runs on its main one
	failover *failover
	// What its model calls took since it was opened here
	spent spent
	// Background tasks it started with /background that still run (background.go)
	background int
	// Calls of that count as the turn running began, so the turn's own are told apart
	turnCalls int
	// How its context is kept within the model's window
	cx compaction
	// Guidance for the reply running, read at the agent's next step: at the session's own agent the person's, at a subagent what the person,
	// the agent that delegated to it or icebath sent it
	steering []*steer
	// What the session runs as a subagent, nil for a session of its own
	child *child
	// How long the subagent the session runs went without progress before it was given up as stale, 0 while it is not
	stale time.Duration
	// Subagents the session's one-shot run started so far
	spawned int
	// Provider, login and reset the session's windows were last told ran out, so a login is told of once until it resets
	exhausted string
	// What the session's model request did last and when, for its liveness; the line its windows show in place while the request waits
	doing   string
	touched time.Time
	wait    string
	// Newest line on the profile's Bot Desktop since the last message, told with the next one
	screen string
	// Route and effort of the turn the person spoke, nil outside one; whether the session was told the voice chat model could not be used
	voice       *voiceTurn
	warnedVoice bool
	// The person cut a spoken reply off, which the next message queued tells the model
	cut bool
	// What its route turned down of the reasoning its requests asked for
	refused refusals
	// Reply the last turn ended with, which the goal judge reads; and whether a watch waits for the session's parked goal to go on
	final     string
	goalWatch bool
	// The last turn used up every model call it may make and was asked to sum up its work, which the run that sent its message hears
	usedUp bool
	// Changes of the session's standing goal, one at a time; taken before mu, never while mu is held
	goalMu sync.Mutex
	// Mixture of agents the reply running goes through, nil for none
	mix *mixing
	// What the @ references of guidance the person sends while the reply runs attach, as the turn running attaches them, and what each
	// attached; nil outside a turn
	referring func(written string) (string, []*sessionsv1.Attachment, error)
	// The last request the session's turn sent its model and the route it went on, which a side question asks over so the provider's
	// prompt cache holds; nil before the session's first request in this process
	sent *sentRequest
	// Scope of the provider's caches its requests share, with the session it was read for (scope.go)
	scoped scoping
	// While its requests ask for the fast tier under automatic or first reply speed, and the models whose provider refused the faster tier
	// for the session's account (speed.go)
	speed speeding
	// The pick for the person's next reply alone that the reply running took up, with the fallback state set aside for it (once.go); nil
	// for none
	once *onceTaken
}

// Records what the session's model request is doing now, which a subagent's liveness counts as progress
func (r *run) touch(doing string) {
	r.mu.Lock()
	r.doing, r.touched = doing, time.Now()
	c := r.child
	r.mu.Unlock()
	c.touch(doing)
}

// Shows the line in place while the request waits on the provider, replaced by the next and cleared by an empty one
func (r *run) waiting(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text == r.wait {
		return
	}
	r.wait = text
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: text}})
}

// What the session runs as a subagent, nil for a session of its own
func (r *run) subagent() *child {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.child
}

// Session the run serves now
func (r *run) sessionID() string {
	if id := r.session.Load(); id != nil {
		return *id
	}
	return ""
}

// Notice and the count of messages the session held when it was given, which places it among them on a replay
type notice struct {
	after int
	text  string
}

const keptNotices = 200

var named = regexp.MustCompile(`^/[A-Za-z][A-Za-z0-9_-]*$`)

func echo(line string) string {
	return "`" + strings.ReplaceAll(line, "`", "'") + "`"
}

// Told a person whose message waits for the reply running
const queuedNote = "Your message is queued. It is sent when the current reply finishes."

// Told a person whose message stops the reply running to go next
const stoppingNote = "Stopping the current reply. Your message is sent next."

// Mark a note of the chat starts a refusal with
const refusedMark = "✗ "

// Why a command was refused, as a note of the chat says it: the mark of a refusal before the words a service gave, without the code they
// carry
func refused(err error) string {
	return refusedMark + tui.Reason(err)
}

// Refusal of a provider the profile does not have
func noProvider(profile, name string) error {
	return fmt.Errorf("The profile %s has no provider named %s. /providers adds it, and /model picks another.", profile, name)
}

func (a *Agent) Close() error {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	// Retries armed for logins stay in their file, armed again when icebath next starts
	a.waits.mu.Lock()
	for id, timer := range a.waits.timers {
		timer.Stop()
		delete(a.waits.timers, id)
	}
	a.waits.mu.Unlock()
	a.working.Wait()
	a.shutdown()
	return nil
}

func (a *Agent) Send(ctx context.Context, id, text string) error {
	return a.Message(ctx, id, text, false, false)
}

// A message the person sent: a command run, else queued, steering or stopping the reply as the settings say. Spoken in voice mode its turn
// runs on the voice chat model; sent after the person cut a spoken reply off, the next message queued tells the model so
func (a *Agent) Message(ctx context.Context, id, text string, voice, interrupted bool) error {
	return a.message(ctx, id, text, voice, interrupted, nil, "")
}

// Message sent from a window, which names the commands it answers itself so a mistyped one is answered with the nearest of those too, and
// the surface it shows the session on, which takes the session up; none for a message of no window
func (a *Agent) message(ctx context.Context, id, text string, voice, interrupted bool, known []string, surface string) error {
	return a.wrote(ctx, id, writing{text: text, voice: voice, interrupted: interrupted, known: known, surface: surface})
}

// A message a person sent and how it came, as a window, a chat app or a code editor hands it to the session
type writing struct {
	text string
	// Spoken in voice mode, so its turn runs on the voice chat model; sent after the person cut a spoken reply off, which the next message
	// queued tells the model
	voice, interrupted bool
	// Commands the window answers itself, so a mistyped one is answered with the nearest of those too; nil for none
	known []string
	// The same commands as a chat app tells of them, which a command that lists the commands lists with the server's; nil from a window,
	// which lists its own itself
	answered []slash.Command
	// The commands the person may run where they wrote, where a chat app limits theirs, which a command that lists the commands lists
	// alone; nil where they may run every one
	commands []string
	// It came from a chat app, which shows a question of the session as choices to pick, so a command typed bare asks what it takes there
	picks bool
	// Images it hands the model, such as those a chat app's message carried
	media []*sessionsv1.Media
	// How soon after the reply running began it waits for that reply where the settings would have it stop the reply; 0 for never
	grace time.Duration
	// Id the chat app the person wrote in knows it by, empty for one typed in a window
	platform string
	// It can wait: it is queued behind the reply running whatever the settings say
	waits bool
	// Hears of the turn the message starts, nil for nothing that waits on it
	turn *ticket
	// Surface the person wrote on, such as tui, a chat app's or acp, which takes the session up as its own; empty for a message no person
	// wrote from a surface, such as one a feature sends
	surface string
	// The message as the person typed it with long pastes folded into chips, kept as its shown form; empty when the text is as typed
	chipped string
}

// Has the surface a person wrote on take the session up as its own when it was another's, as a chat app does with a session it goes on in:
// the turns from then on carry that surface's hints, tools and approvals, until a person writes from another. The terminal app's own
// sessions keep no source, as it makes them; no surface changes nothing, as a run never takes a session up
func (a *Agent) takeUp(ctx context.Context, r *run, surface string) error {
	if surface = strings.ToLower(strings.TrimSpace(surface)); surface == "" {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || platformOf(session) == surface {
		return err
	}
	if surface == "tui" {
		surface = ""
	}
	return store.Update(ctx, r.sessionID(), sessions.Change{Source: &surface})
}

// Message a person sent, with the images it hands the model and what the app it came from knows of it. One with images is never taken
// as guidance for the reply running, which carries text alone: it waits its turn. One that arrives within its grace of the reply
// beginning waits for the reply where the settings would have it stop the reply, and one that can wait is queued behind the reply
// whatever the settings say. Its turn, when it names one, hears of the turn the message starts, and is left as it is by a message that
// starts none of its own, such as a command or guidance the reply running takes
func (a *Agent) wrote(ctx context.Context, id string, message writing) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(message.text)
	if text == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Your message is empty. Type something to send.")
	}
	if err := a.takeUp(ctx, r, message.surface); err != nil {
		return err
	}
	line, _, _ := strings.Cut(text, "\n")
	word, _, _ := strings.Cut(line, " ")
	// A command runs on the session's own settings, or on what the run that sends it asks of its turns, never on a turn running of another's
	settings := a.settingsWith(r, wantsOf(ctx))
	if command, argument, ok := a.slash.Command(settings, text); ok {
		// The pre_command hooks hear of it before it runs, and may refuse it, answer it themselves or turn it into another command
		done, verdict := a.precommand(ctx, id, command.Name, strings.ToLower(strings.TrimPrefix(word, "/")), argument)
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		switch verdict.Action {
		case hooks.Block, hooks.Handled:
			if note := verdict.Said(command.Name); note != "" {
				r.mu.Lock()
				a.notify(r, echo(line)+"\n\n"+note)
				r.mu.Unlock()
			}
			return nil
		case hooks.Rewrite:
			if command, argument, ok = a.slash.Command(settings, strings.TrimSpace("/"+verdict.Command+" "+verdict.Args)); !ok {
				// What the folder of the session can't be read for leaves the commands of its project out of what was meant
				folder, _ := a.sessionDir(ctx, r)
				r.mu.Lock()
				a.notify(r, echo(line)+"\n\n"+a.unknownCommand(settings, folder, "/"+verdict.Command, message.known))
				r.mu.Unlock()
				return nil
			}
		}
		store, err := a.store()
		if err != nil {
			return err
		}
		session, err := store.Get(ctx, r.sessionID())
		if err != nil {
			return err
		}
		note, err := command.Run(ctx, &slash.Call{SessionID: id, Argument: argument, Cwd: session.GetDirectory(), Platform: platformOf(session),
			Config: settings, Commands: message.commands, Answered: message.answered, Picks: message.picks})
		if err != nil {
			note = refused(err)
		}
		if note != "" {
			r.mu.Lock()
			a.notify(r, echo(line)+"\n\n"+note)
			r.mu.Unlock()
		}
		return nil
	}
	if named.MatchString(word) {
		// What the folder of the session can't be read for leaves the commands of its project out of what was meant
		folder, _ := a.sessionDir(ctx, r)
		unknown := a.unknownCommand(settings, folder, word, message.known)
		r.mu.Lock()
		defer r.mu.Unlock()
		// A cut spoken reply waits for the next message queued, past a mistyped command
		r.cut = r.cut || message.interrupted
		a.notify(r, echo(line)+"\n\n"+unknown)
		return nil
	}
	r.mu.Lock()
	// A cut spoken reply waits for the next message queued, past a steer or a refusal
	r.cut = r.cut || message.interrupted
	if err := a.blocked(ctx, r); err != nil {
		a.notify(r, echo(line)+"\n\n"+refused(err))
		r.mu.Unlock()
		return nil
	}
	// A message sent while the reply runs steers it, is queued or stops it to go now, as the session's settings say; the queue of the chat
	// shows where it is until the agent reads it
	mode := agentconfig.BusyQueue
	if r.busy {
		busied := a.config.In(r.profile).With(r.overrides.Layer())
		mode = busied.GetString(agentconfig.BusyInputMode)
		// One written in a chat app does what Chat message while busy says, where it says anything and the session was given no Enter while
		// busy of its own, such as by /busy in the chat
		own := false
		if r.overrides != nil {
			_, own = r.overrides.Values[agentconfig.BusyInputMode]
		}
		if chat := busied.GetString(agentconfig.BusyChatMode); message.picks && chat != "" && !own {
			mode = chat
		}
		// The second of two messages sent in a row is no reason to drop the reply the first began, and a message that can wait never
		// stops or steers the reply that runs
		if message.waits || mode == agentconfig.BusyInterrupt && message.grace > 0 && time.Since(r.began) <= message.grace {
			mode = agentconfig.BusyQueue
		}
	}
	if mode == agentconfig.BusySteer && len(message.media) == 0 {
		r.mu.Unlock()
		if a.steerAll(ctx, r, text, message.voice, message.platform) {
			r.mu.Lock()
			defer r.mu.Unlock()
			a.notify(r, steeredNote(text))
			return nil
		}
		// The reply ended meanwhile, so the message starts the next one
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	r.release()
	// A message that can wait adds nothing to one already waiting that says the same, such as a second hint that something waits
	// elsewhere: the one that waits stands for both
	if message.waits && len(message.media) == 0 && slices.ContainsFunc(r.queue, func(q queued) bool { return q.mine() && q.text == text && len(q.media) == 0 }) {
		return a.kick(r)
	}
	q := r.said(text, message.voice)
	q.media, q.platform, q.ticket, q.chipped = message.media, message.platform, message.turn, message.chipped
	r.push(q.admitted(a.admit(r, text)))
	r.publishQueue()
	if !r.busy {
		return a.kick(r)
	}
	r.yield.Store(true)
	if mode == agentconfig.BusyInterrupt && r.halts(hooks.StopInterrupted) {
		a.notify(r, stoppingNote)
		return nil
	}
	a.notify(r, queuedNote)
	return nil
}

func (a *Agent) Stop(id string) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.halts(hooks.StopAsked)
	return nil
}

func (a *Agent) Watch(ctx context.Context, id, client string, deliver func(*agentv1.WatchResponse) error) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	return a.watch(ctx, r, id, client, deliver)
}

// Reads of the transcript a window that starts watching makes outside the run's lock before it reads it under the lock
const replayReads = 3

// Tells the window of the session of the id how it stands, then of what it does from then on, until the window or icebath goes
func (a *Agent) watch(ctx context.Context, r *run, id, client string, deliver func(*agentv1.WatchResponse) error) error {
	// The state each window reads says whether the session runs on the profile that window works on, the one in use for a watcher that names
	// none
	window := a.config.Profile()
	if settings, err := server.Profile(ctx, a.config, ""); err == nil {
		window = settings.Profile()
	}
	send := func(event *agentv1.WatchResponse) error {
		if state := event.GetState(); state != nil {
			event = proto.Clone(event).(*agentv1.WatchResponse)
			event.GetState().ProfileInUse = state.GetProfile() == window
		}
		return deliver(event)
	}
	if err := a.attach(r, client); err != nil {
		return connect.NewError(connect.CodeResourceExhausted, err.Error())
	}
	defer a.detach(r, client)
	store, err := a.store()
	if err != nil {
		return err
	}
	events := make(chan *agentv1.WatchResponse, 1024)
	state := a.state(r)
	var pending []*agentv1.WatchResponse
	err = a.replayed(ctx, r, store, func() string { return id }, func(messages []*sessionsv1.Message) {
		pending = a.opening(r, state, messages)
		r.watchers[events] = struct{}{}
	})
	if err != nil {
		return err
	}
	defer func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	}()
	for _, event := range pending {
		if err := send(event); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case event, ok := <-events:
			if !ok {
				return connect.NewError(connect.CodeAborted, "This window fell behind the session. Open the session again to see new messages.")
			}
			if err := send(event); err != nil {
				return err
			}
		}
	}
}

// Reads the transcript of the session for a window that starts watching it, and runs take with it under the run's lock, where the window
// is taken among the watchers, so the events it is sent go on from what it was shown, nothing of it lost or told twice. The transcript is
// read outside the lock and taken when no event that changes it was published while it was read, which makes it what a read under the
// lock would have given; the transcript of a session that changes it through every read is read under the lock. Id names the session to
// read as each read begins
func (a *Agent) replayed(ctx context.Context, r *run, store sessions.Store, id func() string, take func(messages []*sessionsv1.Message)) error {
	for range replayReads {
		r.mu.Lock()
		written := r.written
		r.mu.Unlock()
		messages, err := store.Messages(ctx, id(), sessions.Display)
		if err != nil {
			return err
		}
		r.mu.Lock()
		if r.written == written {
			take(messages)
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	messages, err := store.Messages(ctx, id(), sessions.Display)
	if err != nil {
		return err
	}
	take(messages)
	return nil
}

// What a window that starts watching the session is shown first: the state given, the transcript with the notices among its messages, and
// how the reply, the queue, the prompts and the questions stand; r.mu held
func (a *Agent) opening(r *run, state *agentv1.WatchResponse, messages []*sessionsv1.Message) []*agentv1.WatchResponse {
	pending := []*agentv1.WatchResponse{state}
	noted := 0
	for i, message := range messages {
		for ; noted < len(r.notices) && r.notices[noted].after <= i; noted++ {
			pending = append(pending, noticeEvent(r.notices[noted].text))
		}
		pending = append(pending, messageEvent(message))
	}
	for ; noted < len(r.notices); noted++ {
		pending = append(pending, noticeEvent(r.notices[noted].text))
	}
	if r.busy {
		pending = append(pending, busyEvent(true))
	}
	if len(r.waitingMessages()) > 0 {
		pending = append(pending, queueEvent(r))
	}
	if r.text.Len()+r.reasoning.Len() > 0 {
		pending = append(pending, deltaEvent(r.text.String(), r.reasoning.String()))
	}
	if prompts := a.approvals.Pending(r.sessionID()); len(prompts) > 0 {
		pending = append(pending, approvalsEvent(prompts))
	}
	if r.questions != nil {
		pending = append(pending, questionsEvent(r.questions))
	}
	return pending
}

func (a *Agent) store() (sessions.Store, error) {
	return a.sessions.Of(a.config)
}

func (a *Agent) run(id string) (*run, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return nil, err
	}
	return a.runOf(store, session)
}

// Run of the session the record just read is of, which the server holds from now on: the one it holds already, else the session brought
// back to life and held
func (a *Agent) runOf(store sessions.Store, session *sessionsv1.Session) (*run, error) {
	id := session.GetId()
	a.mu.Lock()
	r := a.runs[id]
	a.mu.Unlock()
	if r != nil {
		return r, nil
	}
	if err := a.revive(a.ctx, store, session); err != nil {
		return nil, err
	}
	a.mu.Lock()
	r = a.runs[id]
	made := r == nil
	if made {
		// A session held again ends again, as its hooks know it
		delete(a.ended, id)
		r = &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]struct{}{}, life: runLife{active: time.Now()},
			oneshot: session.GetSource() == oneshotSource, client: storedClient(session), overrides: sessions.OverridesOf(session),
			skills: storedSkills(session)}
		r.session.Store(&id)
		a.runs[id] = r
	}
	a.mu.Unlock()
	if made {
		a.approvals.Watch(id, func() {
			event := approvalsEvent(a.approvals.Pending(id))
			r.mu.Lock()
			defer r.mu.Unlock()
			r.publish(event)
		})
	}
	// A goal parked on something that runs on its own is watched again, so the agent goes on once it is over
	if made {
		if g := goalOf(session); g != nil && g.Status == agentconfig.GoalActive && g.parked() {
			a.watchGoal(r)
		}
	}
	if made && a.approvals.Restore(id, session.GetYolo()) {
		r.mu.Lock()
		a.notify(r, "⚠ "+approvals.SkipKept())
		r.mu.Unlock()
	}
	// What the person sent the session before it was last closed waits in its queue again; a model picked for one reply whose reply a
	// restart cut gives way to what the chat held before
	if made {
		a.restoreLeft(r)
		a.uncut(a.ctx, r)
	}
	a.evict()
	return r, nil
}

// Profile the session runs on
func (r *run) profileName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profile
}

// Settings the session runs with: those of its profile with its own over them, and over those what a run asks of the turn running
func (a *Agent) settings(r *run) *config.Config {
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	return a.settingsWith(r, w)
}

// Settings of the session with what a run asks of a turn over its own, its own alone for nil
func (a *Agent) settingsWith(r *run, w *wants) *config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	overrides := r.overrides
	if w != nil {
		overrides = overrides.Merge(w.settings, nil)
	}
	return a.config.In(r.profile).With(overrides.Layer())
}

// Settings of the session itself, what a run asks of the turn running aside, such as for what the session reports and keeps as its own
func (a *Agent) ownSettings(r *run) *config.Config {
	return a.settingsWith(r, nil)
}

func (a *Agent) start(r *run) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	r.busy, r.began = true, time.Now()
	r.publish(busyEvent(true))
	a.working.Add(1)
	go a.work(r)
	return nil
}

// Runs work the sessions leave behind, such as a title or a lease given back, in the background where Close waits for it; false, the
// work not started, once the agent is closing
func (a *Agent) aside(work func()) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	a.working.Add(1)
	go func() {
		defer a.working.Done()
		work()
	}()
	return true
}

// Sessions this process holds now
func (a *Agent) held() []*run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Values(a.runs))
}

// Whether the run is of a session this process still holds, neither closed nor dropped, and icebath is not closing. A run is looked for
// among all those held, as one that goes on in the session a compression continued it in is held under the new id a moment before it
// takes that id
func (a *Agent) holds(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	for _, held := range a.runs {
		if held == r {
			return true
		}
	}
	return false
}

func (a *Agent) work(r *run) {
	defer a.working.Done()
	var wait lingering
	// A turn ran, so guidance that comes while none runs, such as while the session lingers after it, has no step to wait for; guidance that
	// came before the first is read at its first step
	ran := false
	for {
		r.mu.Lock()
		if r.child == nil && ran {
			a.unsteered(r)
		}
		if !r.ready() && a.ctx.Err() == nil && wait.due(r) {
			r.mu.Unlock()
			if a.linger(r, &wait) {
				continue
			}
			r.mu.Lock()
		}
		// A session closed while its turn ran keeps what the person sent it for when it is held again
		dropped := !a.holds(r)
		if !r.ready() || dropped {
			if dropped && a.ctx.Err() == nil {
				a.leave(r)
			}
			r.busy, r.wait = false, ""
			r.publish(busyEvent(false))
			r.mu.Unlock()
			return
		}
		text, admission := queued{}, ""
		if r.again {
			r.again, admission, r.life.resumed = false, r.life.resumed, ""
		} else {
			// The first message that may go, past what a hold keeps out of line
			at := slices.IndexFunc(r.queue, r.goes)
			text = r.queue[at]
			r.queue = slices.Delete(r.queue, at, at+1)
			admission = text.admission
			r.publishQueue()
		}
		ctx, stop := context.WithCancel(a.ctx)
		if text.scope != nil {
			ctx = text.scope(ctx)
		}
		// What the last turn used up is told of that turn alone
		r.stop, r.usedUp, r.turnCalls = stop, false, r.spent.calls
		r.halt, r.severed = "", hooks.Turn{}
		if text.ticket != nil {
			text.ticket.began(stop)
		}
		r.mu.Unlock()
		// A message going on toward the goal that was reached, paused, cleared or parked since it was queued has nothing to go on toward
		if text.goal && !a.goalGoes(ctx, r) {
			stop()
			continue
		}
		// What a run asks of its message's turn holds for that turn alone
		if text.wants != nil {
			a.want(r, text.wants)
		}
		began := time.Now()
		finish, err := a.enter(ctx, r, admission)
		if err == nil {
			if text.compact != nil {
				err = a.compactNow(ctx, r, text.compact)
			} else {
				err = a.turn(ctx, r, text)
			}
			finish(outcome(ctx, err))
			// A standing goal is judged on the reply of a turn that ended well, and the agent sent on when it is not done; never on the turn of
			// a run nobody types into, which worked on what the run sent rather than on the goal. The judging runs on the turn's context, whose
			// stop the session's Stop calls, so a gate or the judge's call ends with it
			if err == nil && ctx.Err() == nil && text.compact == nil && !text.auto {
				r.mu.Lock()
				reply := r.final
				r.mu.Unlock()
				a.afterTurn(ctx, r, reply, began)
			}
		}
		a.unwant(r)
		// Only a one-shot query answered waits for its background work
		wait.done = wait.done || wait.rounds == 0 && err != nil
		r.mu.Lock()
		// The turn cut short that this one picked up has run, settled or refused, so /continue may pick it up again only once it is cut off anew
		if admission != "" && r.life.resuming == admission {
			r.life.resuming = ""
		}
		r.text.Reset()
		r.reasoning.Reset()
		failed := false
		// A reply stopped from outside is told to the hooks of agent_loop_stopped once the session is let go of, with why and the turn
		// the stop ended
		stopped, cause, severed := ctx.Err() != nil, r.halt, r.severed
		// What failed is told with what may be secret in it masked, a provider's words able to quote a key or a signed address, and what
		// waited for the turn hears it in the same words
		var told error
		switch {
		case stopped:
			a.notify(r, agentlaunch.Stopped)
		case err != nil:
			told = errors.New(agentlaunch.Failed + maskedFailure(strings.TrimPrefix(err.Error(), agentlaunch.Failed)))
			a.notify(r, told.Error())
			failed = true
		}
		if text.ticket != nil {
			end := turnEnd{reply: r.final, err: cmp.Or(told, err), stopped: ctx.Err() != nil, exhausted: r.usedUp,
				answered: r.spent.calls - r.turnCalls}
			if failure, ok := errors.AsType[*provider.APIError](err); ok {
				end.cause, end.provider = string(failure.Kind), failure.Provider
				if reset := resetOf(failure); reset > 0 {
					end.resets = time.Now().Add(reset)
				}
			}
			text.ticket.end(end)
		}
		// Guidance the reply ended before its agent read, however it ended, is the next message in its place among what the person sent, so
		// nothing they typed waits for a step no reply takes; it is queued before a login that ran out holds the queue, so it is held too
		ran = true
		if r.child == nil {
			a.unsteered(r)
		}
		r.mu.Unlock()
		// A turn that failed on the login the session is held to says once that it ran out, and what can be done; what waits is held until
		// the login can be used again, so it does not fail on it in turn. A turn on a model a run named failed on a login of its own
		if failed && (text.wants == nil || !text.wants.routed) {
			a.exhaustedLogin(r)
		}
		if stopped {
			a.loopStopped(r, severed, cause)
		}
		stop()
	}
}

func (a *Agent) route(r *run) (provider.Instance, provider.Route, error) {
	return a.routeIn(r, a.settings(r))
}

// Route of the session on the settings given: a subagent's fixed one, else the model and provider they name
func (a *Agent) routeIn(r *run, settings *config.Config) (provider.Instance, provider.Route, error) {
	return a.routeBy(r, settings, a.credentials.Route)
}

// How the account of a route of a provider is read: Route for a request about to go out, which renews a sign-in that is due while it waits;
// Glance for a view of which provider and model a session runs on, which renews behind
type routing func(instance provider.Instance, model string) (provider.Route, error)

// Route of the session on the settings given, its account read as the routing reads it: a subagent's fixed one, else the model and
// provider they name
func (a *Agent) routeBy(r *run, settings *config.Config, read routing) (provider.Instance, provider.Route, error) {
	r.mu.Lock()
	name, model, c := r.provider, r.model, r.child
	r.mu.Unlock()
	if c != nil && c.place.fixed != nil {
		route := *c.place.fixed
		route.Model = cmp.Or(model, route.Model)
		return standIn(route), route, nil
	}
	// The client's ICEBATH_INFERENCE_PROVIDER, or the profile's for a session with none, picks the provider when nothing else does
	requested, _ := r.shell().Lookup(settings, "ICEBATH_INFERENCE_PROVIDER")
	if requested = strings.ToLower(strings.TrimSpace(requested)); requested == "auto" {
		requested = ""
	}
	return a.routeModelBy(settings, name, cmp.Or(settings.GetString(agentconfig.Provider), requested), cmp.Or(model, settings.GetString(agentconfig.Model)),
		read)
}

// Provider a route of none of the profile's stands for, such as an endpoint of its own: its kind, its address as read and as written, and
// its request format
func standIn(route provider.Route) provider.Instance {
	return provider.Instance{ID: route.Provider, Spec: provider.Spec{Name: route.Spec, BaseURL: route.BaseURL, Mode: route.Mode}, Address: route.Address,
		Known: true}
}

// Instance of the provider the name picks, the first connected for none, and the route of the model on it with its account's credential
func (a *Agent) routeFor(settings *config.Config, name, model string) (provider.Instance, provider.Route, error) {
	return a.routeForBy(settings, name, model, a.credentials.Route)
}

// Instance of the provider the name picks, the first connected for none, and the route of the model on it with its account's credential,
// read as the routing reads it
func (a *Agent) routeForBy(settings *config.Config, name, model string, read routing) (provider.Instance, provider.Route, error) {
	instance, err := a.instance(settings, name)
	if err != nil {
		return instance, provider.Route{}, err
	}
	route, err := read(instance, model)
	if err == nil && route.Model == "" {
		// A kind with no default model lands on the one its catalog names, as one never picked
		if fallback := a.models.Host().DefaultModel(settings, route); fallback != "" {
			route, err = read(instance, fallback)
		}
	}
	return instance, route, err
}

// Provider of the profile with the name, or the first of the kind it names; one of the kind as its plugin sets it up when the profile has
// none of it, such as for a session that leaves the profile's config files out, its credentials coming from the environment
func (a *Agent) provider(settings *config.Config, name string) (provider.Instance, bool) {
	if instance, ok := a.providers.Instance(settings, name); ok {
		return instance, true
	}
	spec, ok := a.providers.Spec(name)
	if !ok {
		return provider.Instance{}, false
	}
	view := settings.View(providerconfig.Key).View(spec.Name)
	if spec.Resolve != nil {
		spec = spec.Resolve(spec, view)
	}
	return provider.Instance{ID: spec.Name, Spec: spec, Known: true, Settings: view}, true
}

// Provider of the profile with the name, or for no name the one icebath detects in its order: a kind taken first, a key set in the
// environment over a signed in account, an account signed in, any with a credential, a kind taken last
func (a *Agent) instance(settings *config.Config, name string) (provider.Instance, error) {
	if name != "" {
		instance, ok := a.provider(settings, name)
		if !ok {
			return instance, noProvider(settings.Profile(), name)
		}
		return instance, nil
	}
	return a.credentials.Auto(settings, a.providers, a.transports.Factories())
}

// The state of the session its windows show, its record read once for its cost, its goal, its folder and its context
func (a *Agent) state(r *run) *agentv1.WatchResponse {
	var session *sessionsv1.Session
	if store, err := a.store(); err == nil {
		if read, err := store.Get(a.ctx, r.sessionID()); err == nil {
			session = read
		}
	}
	// The state shows the provider and the model of the route, which no account of the provider changes, so the account is glanced at: a
	// sign-in due or a limit that may have lifted is seen to behind, and the state told after it shows what came of that
	route, effort := a.ownBy(r, a.credentials.Glance)
	used, window, estimated, compressions := a.dialOf(r, session)
	cost := costOf(session)
	settings := a.settings(r)
	busy := settings.GetString(agentconfig.BusyInputMode)
	title := a.providerTitle(settings, route.Provider)
	// The model is shown as the settings it was read from write it
	model := route.Model
	if instance, ok := a.providers.Instance(settings, route.Provider); ok {
		model = a.shownRoute(r, instance, route)
	}
	goal := shownGoal(session)
	mixture := a.mixtureOf(r)
	folder, project := a.locatedIn(session)
	_, from := a.effortOf(r, false)
	images := a.takesImages(r, settings, route)
	speed, fastUntil := a.speedState(r)
	modelFrom, nextModel := a.modelReach(r)
	hit := cacheHit(session)
	r.mu.Lock()
	defer r.mu.Unlock()
	latency, rate := r.spent.pace()
	// Whether it runs on the profile of the window is told each window as it reads the state
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_State{State: &agentv1.State{
		Started:          session.GetCreated(),
		CacheHit:         hit,
		Latency:          latency,
		TokensPerSecond:  rate,
		Background:       int32(r.background),
		Speed:            speed,
		FastUntil:        fastUntil,
		ModelFrom:        modelFrom,
		ModelOnce:        nextModel,
		Goal:             goal,
		Mixture:          mixture,
		Profile:          r.profile,
		Provider:         route.Provider,
		ProviderTitle:    title,
		Model:            model,
		ReasoningEffort:  effort,
		Yolo:             a.approvals.Skips(r.sessionID()),
		ContextUsed:      int64(used),
		ContextMax:       int64(window),
		ContextEstimated: estimated,
		Compressions:     int32(compressions),
		Cost:             cost,
		BusyInputMode:    busy,
		Directory:        folder,
		Project:          project,
		EffortFrom:       from,
		Images:           images,
	}}}
}

// Dollars the model calls of the session the record is of cost so far as the store counts them, the provider's figure over the estimate;
// 0 when not known, as for no record
func costOf(session *sessionsv1.Session) float64 {
	if actual := session.GetUsage().GetActualCost(); actual > 0 {
		return actual
	}
	return session.GetUsage().GetEstimatedCost()
}

// How full the session's context is for the dial of its status line: the size, the window, whether the size is estimated, and the
// compressions so far; zeros while nothing is known
func (a *Agent) dial(r *run) (int, int, bool, int) {
	return a.dialOf(r, nil)
}

// The dial of the session with its record as just read, nil when it was not read, which tells whether the record keeps a count of the
// provider's the context could be measured from. Where the transcript stands is read first: when it stands where it stood as the size kept
// was worked out, the messages are those that size was worked out from, and it is given again without reading them
func (a *Agent) dialOf(r *run, session *sessionsv1.Session) (int, int, bool, int) {
	if a.contexts == nil {
		return 0, 0, false, 0
	}
	engine := a.contexts.Engine(r.sessionID())
	if engine == nil {
		return 0, 0, false, 0
	}
	status := engine.Status()
	store, err := a.store()
	if err != nil || status.Window <= 0 {
		return 0, 0, false, status.Compressions
	}
	id := r.sessionID()
	// A record read that keeps no count has none to take up, so the store is not asked for it again
	restoring := session == nil || keepsAnchor(session)
	at := markOf(a.ctx, store, id)
	if used, estimated, ok := r.unmoved(at, restoring); ok {
		return min(used, status.Window), status.Window, estimated, status.Compressions
	}
	history, err := store.Messages(a.ctx, id, sessions.Model)
	if err != nil || len(history) == 0 {
		return 0, status.Window, false, status.Compressions
	}
	if restoring {
		a.restoreAnchor(a.ctx, r, history)
	}
	used, estimated := r.measured(history, at)
	return min(used, status.Window), status.Window, estimated, status.Compressions
}

func (a *Agent) changed(r *run) {
	state := a.state(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(state)
}

// Effort the session's model calls ask for: the voice chat effort through a turn the person spoke, else the session's own; what the route
// turned down of reasoning left out
func (a *Agent) effort(r *run) string {
	// A subagent's own effort, else what a run asks of the turn, the session's own, the effort of the model the call takes, the profile's
	effort, _ := a.effortOf(r, true)
	r.mu.Lock()
	v, refused, mix := r.voice, r.refused, r.mix
	r.mu.Unlock()
	if v != nil && v.effort != "" {
		effort = v.effort
	}
	if mix != nil && mix.m.effort != "" {
		effort = mix.m.effort
	}
	return refused.apply(effort)
}

// Effort the session is set to: a subagent's own, else the session's own setting, the effort of its model by name, the profile's, what a
// run asks of the turn running aside
func (a *Agent) ownEffort(r *run) string {
	effort, _ := a.effortOf(r, false)
	return effort
}

func (a *Agent) append(store sessions.Store, r *run, message *sessionsv1.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.charged(message)
	if err := store.Append(a.ctx, r.sessionID(), sessions.Guard{Turn: a.holder(r)}, message); err != nil {
		if err := a.divert(r, err, message); err != nil {
			return err
		}
	}
	r.text.Reset()
	r.reasoning.Reset()
	r.publish(messageEvent(message))
	return nil
}

func (r *run) delta(text, reasoning string) {
	r.mu.Lock()
	r.text.WriteString(text)
	r.reasoning.WriteString(reasoning)
	r.publish(deltaEvent(text, reasoning))
	c := r.child
	r.mu.Unlock()
	c.streamed(text, reasoning)
}

// Drops the reply streamed so far, which the next one replaces
func (r *run) restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Restart: true}}})
}

func (r *run) publish(event *agentv1.WatchResponse) {
	switch event.GetEvent().(type) {
	case *agentv1.WatchResponse_Message, *agentv1.WatchResponse_Rewind, *agentv1.WatchResponse_Changed, *agentv1.WatchResponse_Continued:
		r.written++
	}
	for events := range r.watchers {
		select {
		case events <- event:
		default:
			delete(r.watchers, events)
			close(events)
		}
	}
}

// Keeps the notice for later watchers and shows it to those watching now, r.mu held. The messages shown are counted under the lock, as an
// append stores and publishes a message under it, so the count is of the messages published before the notice, where a replay places it
func (a *Agent) notify(r *run, text string) {
	after := 0
	if store, err := a.store(); err == nil {
		if shown, err := sessions.ShownCount(a.ctx, store, r.sessionID()); err == nil {
			after = shown
		}
	}
	r.notices = append(r.notices, notice{after: after, text: text})
	if len(r.notices) > keptNotices {
		r.notices = r.notices[len(r.notices)-keptNotices:]
	}
	r.publish(noticeEvent(text))
}

// Drops the notices given after the first keep messages, for a session cut back to them, r.mu held
func (r *run) forget(keep int) {
	for i := range r.notices {
		r.notices[i].after = min(r.notices[i].after, keep)
	}
}

func messageEvent(message *sessionsv1.Message) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: message}}
}

func deltaEvent(text, reasoning string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: text, Reasoning: reasoning}}}
}

// Event of the approval prompts waiting, none when nothing waits
func approvalsEvent(prompts []approvals.Prompt) *agentv1.WatchResponse {
	pending := make([]*agentv1.Approval, len(prompts))
	for i, p := range prompts {
		approval := &agentv1.Approval{Id: p.ID, Command: p.Command, Reason: p.Description, Keys: p.Keys, SmartDenied: p.SmartDenied, Title: p.Title,
			Deadline: timestamppb.New(p.Deadline)}
		for _, choice := range p.Choices {
			approval.Choices = append(approval.Choices, &agentv1.Choice{Value: choice.Value, Label: choice.Label})
		}
		for _, edit := range p.Edits {
			approval.Edits = append(approval.Edits, &agentv1.Edit{Path: edit.Path, Before: edit.Before, After: edit.After})
		}
		pending[i] = approval
	}
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Approvals{Approvals: &agentv1.Approvals{Pending: pending}}}
}

func noticeEvent(text string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Notice{Notice: text}}
}

func busyEvent(busy bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: busy}}
}

// Adds a message the session gets from outside a turn, such as one a background process sends as it ends: shown to the user by its title
// and answered in a turn of its own, after the one running
func (a *Agent) deliver(r *run, notice tools.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if notice.Title != "" {
		a.notify(r, notice.Title)
	}
	if notice.Text == "" {
		return nil
	}
	r.push(queued{text: notice.Text, notice: true})
	return a.kick(r)
}
