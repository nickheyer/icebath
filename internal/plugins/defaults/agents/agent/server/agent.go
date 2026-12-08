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
	"github.com/rs/zerolog/log"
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
	"github.com/nickheyer/icebath/v2/internal/packages"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/references"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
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
	// The turns running now, one at a time for each session, and the windows that reach the server
	life *agentLife
	// Git worktrees subagents work in apart from their parent's checkout
	worktrees *worktrees.Worktrees
	// Named groups of folders the sessions' folders lie in, which their status names. nil where no host keeps them
	projects *projects.Projects
	// Backends that route each task of delegate_task to where its subagent runs
	delegation *delegation.Registry
	// Subagents running in this process, and the background delegations told to their sessions as they end
	tree  *spawnTree
	async *delegations
	// Kept spawn trees as their list shows them, by the file each was read from (subagents.go)
	listings treeListings
	// Retries sessions armed for the account they are on to reset
	waits accountWaits
	// Lifecycle hook points the turns fire, which plugins and the user's shell hooks set callbacks on
	hooks *hooks.Hooks
	// Chat apps of the profiles, which say who wrote the message a turn of a chat answers. nil until they are handed over
	chats *gateway.Registry
	// What saves the trajectory of a session as each of its replies ends, while the settings say so
	trajectories *trajectories.Trajectories
	// What counts the tokens of a session's requests with its model's own tokenizer. nil until it is handed over
	tokenizers *tokenizers.Tokenizers
	// What attaches what the @ references of a user's message name. nil until it is handed over
	references *references.References
	// Sessions whose on_session_finalize hooks ran, which their end tells no more. And the pre_command hooks of each session waiting their
	// turn
	ended    map[string]bool
	commands map[string]*observing
	// What the user sent sessions let go of before the agent read it, by session, which waits in the queue once the session is run again
	left map[string][]queued
	// What hears of what the agent does on its own in its sessions as it happens, such as what measures the agent (told.go)
	hearing hearing
	// Sessions that wait for a failing provider now (ladder.go)
	outages outages
	// Whether each model takes the images of a message as they are, as last found out (attach.go)
	seeing seeing
	// Why the replies of a profile may not start while icebath is paused. nil until the emergency stop is handed over (pause.go)
	pausing atomic.Pointer[func(profile string) string]
	// Streams of the sessions this process runs, told when that list or a field of it changes (ongoing.go)
	ongoing ongoing
	// titling starts followTitles and followOwners once, the first time a session runs here
	titling sync.Once
	// Wakes the look at who owns the sessions this process runs (recheckOwners)
	rechecks chan struct{}

	mu      sync.Mutex
	runs    map[string]*run
	working sync.WaitGroup
	// Notes told the agent with the next reply of each session, which start none, such as reactions people put on replies (reacted.go)
	nextNotes map[string][]string
}

type run struct {
	// Session the run serves, which a compression that continued the conversation in a new session moves on
	session atomic.Pointer[string]

	mu sync.Mutex
	// watchers maps each watcher's channel to its backlog. A window's watch has a backlog. Any other watcher has nil and is dropped once it
	// falls behind
	watchers map[chan *agentv1.WatchResponse]*backlog
	// Window that holds the session, empty for the server itself or nobody, the surface that has the session now, and its title as its
	// windows were last told it; r.mu held
	holder, surface, title string
	// Account of its provider the session is on, which its requests keep while the choice allows
	seat *credentials.Seat
	// Taken around each change of the transcript and the event that tells it, and by a window reading the transcript as it starts to watch,
	// so the window misses nothing and is told nothing twice. Never taken with mu held
	writing sync.Mutex
	// Admission writes of the session, made in order outside its locks (lifecycle.go)
	ledger ledger
	// Id of the last message the windows were shown, which places a notice among them
	shown int64
	// Checkpoints put back in the session's folder up to this time were told its agent (restored.go)
	restored time.Time
	// Tells the streams of the sessions this process runs that one of them changed
	stir  func()
	queue []queued
	// Why what waits in the queue is held out of line, empty while it goes in its turn. And the provider whose account ran out that it
	// waits on, empty for a hold of another reason
	held, heldOn string
	// Last number given in the order of what the queue and the steering hold
	seq   int
	again bool
	busy  bool
	// When the reply running began
	began time.Time
	stop  context.CancelFunc
	// Why the reply running was stopped from outside, as agent_loop_stopped names it, empty while nothing stopped it. And the turn the
	// stop ended, as it ended (stopped.go)
	halt      string
	severed   hooks.Turn
	text      strings.Builder
	reasoning strings.Builder
	// Model calls the turn running made so far and the most it may make, zero for no limit. The model its last call asked for and the
	// one the provider said served it, empty where it named none (turn.go), which a window shows
	step, steps   int
	asked, served string
	// Questions the clarify tool waits on the user for, and where their outcome goes once settled
	questions *agentv1.Questions
	settled   chan string
	// What a command typed bare in a chat app does with the answer to the question it asked there in place of a list, which waits as the
	// questions above with no outcome to settle. nil while the questions are the clarify tool's (picks.go)
	picked func(ctx context.Context, answer string) (string, error)
	// Profile the session runs on, whose providers, accounts and settings it uses
	profile  string
	provider string
	model    string
	effort   string
	// notices lists every notice the session showed, including those its earlier runs stored, so a watcher that comes later sees each
	// notice in its place. noting makes the writes that store each notice, in order and outside the run's locks
	notices []notice
	noting  ledger
	// reading marks a run made only to read a session by (detached, newChat), which never stores a notice
	reading bool
	// known is the session's record as last read, with its first message as its preview. Its listing and its state fall back on it while
	// the store can't be read. It is read and written with r.mu held
	known *sessionsv1.Session
	// started is when the session's conversation began, read once because it never changes. routed is the provider title and model that
	// its state last showed, which its listing shows while its record has no model or provider. Both are read and written with r.mu held
	started *timestamppb.Timestamp
	routed  routedAs
	// Size of its context as last worked out, with what it was worked out from (phases.go)
	sized sizing
	// System prompt of the session, built on its first turn and kept until what it was made for changes
	system *system
	// What the sections of its prompt keep for the life of the session, such as the workspace snapshot
	kept map[string]string
	// The user sent a message while the reply ran, for a long running tool to hand its work to the background
	yield atomic.Bool
	// Windows watching the session, admissions of its queued messages and when it is let go of
	life runLife
	// A command asked that this process let go of the session once the command's note is told, such as a handoff to a chat app another
	// icebath is connected to, which takes it up
	released atomic.Bool
	// The run was let go of only because nothing kept it here, so a message queued on it after that, numbered past idledSeq, goes on in the
	// session's next run; r.mu held
	idled    bool
	idledSeq int
	// The session answers one query of a one-shot run, so it waits for its background work before it ends
	oneshot bool
	// delegated marks a subagent session, which the per-profile limit leaves out.
	delegated bool
	// The client of the last message waits for its turn alone, as a query run of the command line does: nobody answers the turn's prompts and
	// nothing is left to tell the session after it
	finite atomic.Bool
	// Shell of the session's client, as the session froze it from its first message. nil when it was sent none
	client *tools.Client
	// Settings the session runs with over its profile's, such as what a launch of the command line asked of it, and the skills its prompt
	// loads. nil for none
	overrides *sessions.Overrides
	skills    []string
	// What a run asks of the turn running, in a session it did not make, which that turn's settings and prompt take. nil for none
	wants *wants
	// Files the writes of the turn running landed in, which verify on stop asks about before it ends
	edited []string
	// Edits of files that failed in the turn running and were not made good since, which its reply is footed with (unmade.go). nil outside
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
	// Guidance for the reply running, read at the agent's next step: at the session's own agent the user's, at a subagent what the user,
	// the agent that delegated to it or icebath sent it
	steering []*steer
	// What the session runs as a subagent, nil for a session of its own
	child *child
	// How long the subagent the session runs went without progress before it was given up as stale, 0 while it is not
	stale time.Duration
	// Subagents the session's one-shot run started so far
	spawned int
	// Provider, account and reset the session's windows were last told ran out, so an account is told of once until it resets
	exhausted string
	// What the windows were last told of an account that ran out, told again to a window that opens while the session waits on it
	limit *agentv1.AccountExhausted
	// What the session's model request did last and when, for its liveness. The line its windows show in place while the request waits
	doing   string
	touched time.Time
	wait    string
	// Newest line on the profile's Bot Desktop since the last message, told with the next one
	screen string
	// Route and effort of the turn the user spoke, nil outside one. Whether the session was told the voice mode model could not be used
	voice       *voiceTurn
	warnedVoice bool
	// The user cut a spoken reply off, which the next message queued tells the model
	cut bool
	// Reply the last turn ended with, which the goal judge reads. And whether a watch waits for the session's parked goal to go on
	final     string
	goalWatch bool
	// The last turn used up every model call it may make and was asked to sum up its work, which the run that sent its message hears
	usedUp bool
	// The last turn failed, which the list of the sessions this process runs shows until the next one ends well
	failed bool
	// Changes of the session's standing goal, one at a time. Taken before mu, never while mu is held
	goalMu sync.Mutex
	// Mixture of agents the reply running goes through, nil for none
	mix *mixing
	// What the @ references of guidance the user sends while the reply runs attach, as the turn running attaches them, and what each
	// attached. nil outside a turn
	referring func(written string) (string, []*sessionsv1.Attachment, error)
	// The last request the session's turn sent its model and the route it went on, which a side question asks over so the provider's
	// prompt cache holds. nil before the session's first request in this process
	sent *sentRequest
	// Scope of the provider's caches its requests share, with the session it was read for (scope.go)
	scoped scoping
	// While its requests ask for the fast tier under automatic or first reply speed, and the models whose provider refused the faster tier
	// for the session's account (speed.go)
	speed speeding
	// The pick for the user's next reply alone that the reply running took up, with the fallback state set aside for it (once.go); nil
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

// waiting shows the line while the request waits on the provider, replaced by the next and cleared by an empty one. The windows are shown
// what the session does now (activityNow), so a line cleared here never hides a compaction that still runs.
func (r *run) waiting(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text == r.wait {
		return
	}
	r.wait = text
	r.publish(activityEvent(r.activityNow()))
}

// activityNow returns what the session does besides its reply, r.mu held: compacting its context while that runs, otherwise what its
// model request waits on, and empty for neither.
func (r *run) activityNow() string {
	return cmp.Or(r.cx.status, r.wait)
}

// waitsOnUser reports whether the session waits on its user for answers to its questions or for a choice about an account that ran out,
// with r.mu held. Pending approval prompts are read from the approvals separately, never under the agent's lock.
func (r *run) waitsOnUser() bool {
	return r.questions != nil || r.heldOn != ""
}

func activityEvent(text string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: text}}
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

// Window that holds the session, empty for the server itself or nobody
func (r *run) heldBy() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holder
}

// A notice is a line that the session showed outside its messages. On a replay it follows the message with the id in after.
type notice struct {
	after int64
	text  string
}

var named = regexp.MustCompile(`^/[A-Za-z][A-Za-z0-9_-]*$`)

func echo(line string) string {
	return "`" + strings.ReplaceAll(line, "`", "'") + "`"
}

// Told a person whose message waits for the reply running
const queuedNote = "Your message is queued. It is sent when the current reply finishes."

// Told a person whose message stops the reply running to go next
const stoppingNote = "Stopping the current reply. Your message is sent next."

// Mark a note of the session starts a refusal with
const refusedMark = "✗ "

// Why a command was refused, as a note of the session says it: the mark of a refusal before the words a service gave, without the code they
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
	// Retries armed for accounts stay in their file, taken over by the process that next runs their sessions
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

// A message the user sent: a command run, otherwise queued, steering or stopping the reply as the settings say. Spoken in voice mode its
// turn runs on the voice mode model. Sent after the user cut a spoken reply off, the next message queued tells the model so
func (a *Agent) Message(ctx context.Context, id, text string, voice, interrupted bool) error {
	return a.message(ctx, id, text, voice, interrupted, nil, "")
}

// Message sent from a window, which names the commands it answers itself so a mistyped one is answered with the nearest of those too, and
// the surface it shows the session on, which takes the session up. None for a message of no window
func (a *Agent) message(ctx context.Context, id, text string, voice, interrupted bool, known []string, surface string) error {
	return a.wrote(ctx, id, writing{text: text, voice: voice, interrupted: interrupted, known: known, surface: surface})
}

// A message a user sent and how it came, as a window, a chat app or a code editor hands it to the session
type writing struct {
	text string
	// Spoken in voice mode, so its turn runs on the voice mode model. Sent after the user cut a spoken reply off, which the next message
	// queued tells the model
	voice, interrupted bool
	// Commands the window answers itself, so a mistyped one is answered with the nearest of those too. nil for none
	known []string
	// The same commands as a chat app tells of them, which a command that lists the commands lists with the server's. nil from a window,
	// which lists its own itself
	answered []slash.Command
	// The commands the user may run where they wrote, where a chat app limits theirs, which a command that lists the commands lists
	// alone. nil where they may run every one
	commands []string
	// It came from a chat app, which shows a question of the session as choices to pick, so a command typed bare asks what it takes there
	picks bool
	// Images it hands the model, such as those a chat app's message carried
	media []*sessionsv1.Media
	// How soon after the reply running began it waits for that reply where the settings would have it stop the reply; 0 for never
	grace time.Duration
	// Id the chat app the user wrote in knows it by, empty for one typed in a window
	platform string
	// It can wait: it is queued behind the reply running whatever the settings say
	waits bool
	// Hears of the turn the message starts, nil for nothing that waits on it
	turn *ticket
	// Surface the user wrote on, such as tui, a chat app's or acp, which takes the session up as its own. Empty for a message no person
	// wrote from a surface, such as one a feature sends
	surface string
	// The message as the user typed it with long pastes folded into chips, kept as its shown form. Empty when the text is as typed
	chipped string
}

// Has the surface a user wrote on take the session up as its own when another had it, as a chat app does with a session it goes on in:
// the turns from then on carry that surface's hints, tools and approvals, until a user writes from another. Where the session was made
// never changes. No surface changes nothing, as a run never takes a session up
func (a *Agent) takeUp(ctx context.Context, r *run, surface string) error {
	if surface = strings.ToLower(strings.TrimSpace(surface)); surface == "" {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return err
	}
	if platformOf(session) != surface {
		if err := store.Update(ctx, r.sessionID(), sessions.Change{Surface: &surface}); err != nil {
			return err
		}
	}
	a.surfaced(r, surface)
	return nil
}

// Has the run follow the surface that has its session now, as the record says it. A session a chat app, an editor or a run has is the
// server's own, so the window that held it writes it no more
func (a *Agent) surfaced(r *run, surface string) {
	r.mu.Lock()
	changed := r.surface != surface
	if changed {
		r.surface = surface
		if !leftBehind(surface) {
			r.holder = ""
		}
	}
	r.mu.Unlock()
	if changed {
		a.stir()
	}
}

// wrote handles a message a user sent, with the images it passes to the model and the source app's details about it. A message with
// images is never used as guidance for the running reply, which accepts only text, so it waits its turn. A message that arrives within its
// grace period after the reply began waits for that reply when the settings would stop the reply, and a message that can wait is queued
// behind the reply regardless of the settings. Its turn ticket, when set, is notified of the turn the message starts, and stays unchanged
// for a message that does not start a turn, such as a command or guidance for the running reply.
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
				a.tell(r, echo(line)+"\n\n"+note)
			}
			return nil
		case hooks.Rewrite:
			if command, argument, ok = a.slash.Command(settings, strings.TrimSpace("/"+verdict.Command+" "+verdict.Args)); !ok {
				// What the folder of the session can't be read for leaves the commands of its project out of what was meant
				folder, _ := a.sessionDir(ctx, r)
				a.tell(r, echo(line)+"\n\n"+a.unknownCommand(settings, folder, "/"+verdict.Command, message.known))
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
		// A skill's command may install a program the skill lacks, so the session's approvals ask you first
		consent := &tools.Env{Cwd: session.GetDirectory(), Config: settings, Platform: platformOf(session)}
		a.approvals.Bind(consent, approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load()})
		ctx = packages.WithConsent(ctx, tools.ConsentOf(consent))
		note, err := command.Run(ctx, &slash.Call{SessionID: id, Argument: argument, Cwd: session.GetDirectory(), Platform: platformOf(session),
			Config: settings, Commands: message.commands, Answered: message.answered, Picks: message.picks})
		if err != nil {
			note = refused(err)
		}
		if note != "" {
			a.tell(r, echo(line)+"\n\n"+note)
		}
		// A command that hands the session to another icebath has it let go of here once its note is told, the windows going on viewing it
		if r.released.Swap(false) {
			a.close(r, "")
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
	// A message the terminal app sends to a session with no model goes back unsent, so the window opens the Model step with it kept
	if message.surface == "tui" {
		if why := a.modelless(r, settings); why != "" {
			return connect.NewError(connect.CodeFailedPrecondition, why).WithDetail(&connect.ErrorDetail{Type: agentconfig.NeedsModel})
		}
	}
	// A turn cut short when icebath stopped holds the session until it is picked up or dropped. The store is read before the run's lock
	block := a.blocked(ctx, r)
	r.mu.Lock()
	// A cut spoken reply waits for the next message queued, past a steer or a refusal
	r.cut = r.cut || message.interrupted
	if block != nil {
		a.notify(r, echo(line)+"\n\n"+refused(block))
		r.mu.Unlock()
		return nil
	}
	// A message sent while the reply runs steers it, is queued or stops it to go now, as the session's settings say. The queue of the
	// session shows where it is until the agent reads it
	mode := agentconfig.BusyQueue
	if r.busy {
		busied := a.config.In(r.profile).With(r.overrides.Layer())
		mode = busied.GetString(agentconfig.BusyInputMode)
		// A chat app's message follows Chat message while busy, unless /busy set the session's own
		own := false
		if r.overrides != nil {
			_, own = r.overrides.Values[agentconfig.BusyInputMode]
		}
		if message.picks && !own {
			mode = busied.GetString(agentconfig.BusyChatMode)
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

// Stops the reply running in the session. One no process runs has none. One another live process runs is refused, as only that
// process can stop it
func (a *Agent) Stop(id string) error {
	r := a.here(id)
	if r == nil {
		return a.elsewhere(id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.halts(hooks.StopAsked)
	return nil
}

// Run of the session of the id this process has now, nil for none. Nothing is taken
func (a *Agent) here(id string) *run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runs[id]
}

// Refusal of a change of a session this process does not run when another live process runs it, nil when none does
func (a *Agent) elsewhere(id string) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return err
	}
	owner := session.GetOwner()
	if owner == nil || owner.GetHere() {
		return nil
	}
	process := running.Process{Key: owner.GetProcess(), PID: int(owner.GetPid()), Purpose: owner.GetPurpose(), Host: owner.GetHost()}
	if owner.GetSince() != nil {
		process.Started = owner.GetSince().AsTime()
	}
	return &sessions.Elsewhere{Session: id, Owner: process}
}

// Watch shows the session to a caller in this process, such as a code editor's window, until the caller or icebath stops: the run's
// stream when this process runs the session, otherwise the session from the store.
func (a *Agent) Watch(ctx context.Context, id, client string, deliver func(*agentv1.WatchResponse) error) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return err
	}
	return a.watchSession(ctx, session, client, true, deliver)
}

// watchSession shows the session to the window that watches it, until the window or icebath stops: first the session's current state,
// then everything it does. A session run by this process is joined. A terminal's session not run by any live process is taken up for the
// window (shown), so the window shows it complete and the list of running sessions lists it, even long after an earlier run was released.
// Any other session is shown from the store, and joined once this process takes it up. Scoped says that the session runs on the window's
// profile, unlike a session that the window follows to another profile.
func (a *Agent) watchSession(ctx context.Context, session *sessionsv1.Session, client string, scoped bool,
	deliver func(*agentv1.WatchResponse) error) error {
	// A window that names a session a compression continued, such as one a saved layout brings back, is moved to the newest session first
	if session.GetEndReason() == sessions.EndCompression {
		if store, err := a.store(); err == nil {
			if tip, err := store.Tip(ctx, session.GetId()); err == nil && tip != "" && tip != session.GetId() {
				if read, err := store.Get(ctx, tip); err == nil {
					if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: tip}}); err != nil {
						return err
					}
					session = read
				}
			}
		}
	}
	r, made := a.here(session.GetId()), false
	if r == nil && scoped {
		r, made = a.shown(session, client)
	}
	if r != nil {
		err := a.watch(ctx, r, client, 0, 0, deliver)
		switch {
		case made && connect.CodeOf(err) == connect.CodeResourceExhausted:
			// A run made for this window and then refused by a limit is released immediately, and the window shows the session from the store
			a.closeIdle(r)
		case !errors.Is(err, errUnwatched):
			return err
		}
	}
	return a.view(ctx, session, client, scoped, deliver)
}

// shown takes the session up for the window that shows it, the same way the window's first message would take it, when it is a terminal's
// session that no live process runs and nobody ended. A subagent's session belongs to its task, and a chat app, a schedule or an editor
// owns its own sessions, so those are never taken up for a window. It returns the run, nil when the session was not taken up, and whether
// the run was made now. A run made now is held again by the window that held the session's earlier run (take).
func (a *Agent) shown(session *sessionsv1.Session, client string) (*run, bool) {
	owner := session.GetOwner()
	switch {
	case client == "", session.GetEnded() != nil, session.GetRelation() == sessions.RelationSubagent, !leftBehind(surfaceOf(session)),
		owner != nil && !owner.GetHere():
		return nil, false
	}
	store, err := a.store()
	if err != nil {
		return nil, false
	}
	r, made, err := a.take(store, session)
	if err != nil {
		log.Debug().Str("session", session.GetId()).Err(err).Msg("A shown session could not be taken up for its window")
		return nil, false
	}
	if made && client != "" {
		r.mu.Lock()
		if r.holder == "" && r.life.gone == "" && leftBehind(r.surface) && !r.delegated {
			r.holder = client
		}
		r.mu.Unlock()
	}
	return r, made
}

// A run was let go of before the window that asked to watch it was taken among its watchers, having been told nothing
var errUnwatched = errors.New("the session was released before the window could attach to it")

// watch shows the window the run's session: first its current state, then everything it does, until the window or icebath stops. The
// messages up to the id after, and the first noted notices, were shown already, so they are not shown again. A window that falls behind,
// such as one with a terminal that stopped reading for a while, is never dropped: what the window has not taken yet waits in its backlog.
func (a *Agent) watch(ctx context.Context, r *run, client string, after int64, noted int,
	deliver func(*agentv1.WatchResponse) error) error {
	// The state each window reads says whether the session runs on the profile that window works on, none for a watcher that names none,
	// and whether that window may write it
	window := ""
	if settings, err := server.Profile(ctx, a.config, ""); err == nil {
		window = settings.Profile()
	}
	own := server.Own(ctx)
	send := func(event *agentv1.WatchResponse) error {
		if state := event.GetState(); state != nil {
			event = proto.Clone(event).(*agentv1.WatchResponse)
			state = event.GetState()
			state.ProfileInUse = state.GetProfile() == window
			r.mu.Lock()
			state.Holder = r.holder
			state.Mine = a.mayWrite(r, client, own)
			r.mu.Unlock()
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
	// The channel is closed once the run is released. Everything the session does reaches the window through its backlog
	events, behind := make(chan *agentv1.WatchResponse), newBacklog()
	state := a.state(r)
	var pending []*agentv1.WatchResponse
	// A run let go of before the window was taken among its watchers tells it nothing more, so the window watches the session again
	gone := false
	err = a.replayed(ctx, r, store, r.sessionID, func(messages []*sessionsv1.Message) {
		if gone = !a.holds(r); gone {
			return
		}
		shown := messages[:0:0]
		for _, message := range messages {
			if message.GetId() > after {
				shown = append(shown, message)
			}
		}
		pending = a.opening(r, state, shown, noted)
		r.watchers[events] = behind
	})
	if err != nil {
		return err
	}
	if gone {
		return errUnwatched
	}
	defer func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	}()
	// The subagents working under the session are read after the window joined, so a subagent that starts in the meantime is never missed
	for _, event := range append(pending, a.atWork(r)...) {
		if err := send(event); err != nil {
			return err
		}
	}
	flush := func() error {
		r.mu.Lock()
		taken := behind.take()
		r.mu.Unlock()
		for _, event := range taken {
			if err := send(event); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case <-behind.wake:
			if err := flush(); err != nil {
				return err
			}
		case <-events:
			// The run was released: the window is shown what the run did before, then opens the session again
			if err := flush(); err != nil {
				return err
			}
			return connect.NewError(connect.CodeAborted, "This process released the session, so the window opens it again.")
		}
	}
}

// A backlog queues the events published to one window's watch until the window takes them, however far behind the window falls, so a
// window is never dropped for being slow. Consecutive reply pieces are joined into one, so a reply streamed while the window is behind
// grows the backlog only by its text. Every field is read and written with r.mu held.
type backlog struct {
	events []*agentv1.WatchResponse
	wake   chan struct{}
}

func newBacklog() *backlog {
	return &backlog{wake: make(chan struct{}, 1)}
}

// add puts the event at the end of the backlog and wakes the window's watch, r.mu held. The events are shared by every watcher, so a joined
// piece of the reply is a new event.
func (b *backlog) add(event *agentv1.WatchResponse) {
	n := len(b.events)
	last, next := (*agentv1.Delta)(nil), event.GetDelta()
	if n > 0 {
		last = b.events[n-1].GetDelta()
	}
	if last != nil && next != nil && !last.GetRestart() && !next.GetRestart() {
		b.events[n-1] = deltaEvent(last.GetText()+next.GetText(), last.GetReasoning()+next.GetReasoning())
	} else {
		b.events = append(b.events, event)
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// take returns the events in the backlog, oldest first, and empties it, r.mu held.
func (b *backlog) take() []*agentv1.WatchResponse {
	taken := b.events
	b.events = nil
	return taken
}

// atWork returns a start event for each subagent working under the run's session, with its current progress, so a window that opens the
// session while subagents work shows them the same way a window that watched them start shows them.
func (a *Agent) atWork(r *run) []*agentv1.WatchResponse {
	var out []*agentv1.WatchResponse
	for _, c := range a.tree.snapshot() {
		if c.root() != r {
			continue
		}
		event := c.event("start")
		if event.GetStatus() == "queued" {
			event.Kind = "spawn_requested"
		}
		out = append(out, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}})
	}
	return out
}

// Reads the transcript of the session for a window that starts watching it, and runs take with it under the run's lock, where the window
// is taken among the watchers. No change of the transcript is written or told meanwhile, so the events the window is sent go on from what
// it was shown, nothing of it lost or told twice. Id names the session to read
func (a *Agent) replayed(ctx context.Context, r *run, store sessions.Store, id func() string, take func(messages []*sessionsv1.Message)) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	messages, err := store.Messages(ctx, id(), sessions.Display)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	take(messages)
	return nil
}

// opening returns what a window that starts watching the session is shown first, with r.mu held: the state given, the title, the
// transcript with the notices in their places among its messages, and the current state of the reply, the queue, the prompts, the
// questions, an account that ran out, and the session's activity besides its reply. The first noted notices were shown already and are
// left out.
func (a *Agent) opening(r *run, state *agentv1.WatchResponse, messages []*sessionsv1.Message, noted int) []*agentv1.WatchResponse {
	// The title is told even while the session has none, as a window takes its title from the Title events alone
	pending := []*agentv1.WatchResponse{state, {Event: &agentv1.WatchResponse_Title{Title: r.title}}}
	noted = min(max(noted, 0), len(r.notices))
	for _, message := range messages {
		for ; noted < len(r.notices) && r.notices[noted].after < message.GetId(); noted++ {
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
	// An account the session waits on is asked about in a window opened after it ran out, as in one that watched then
	if r.heldOn != "" && r.limit != nil {
		pending = append(pending, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Exhausted{Exhausted: r.limit}})
	}
	if doing := r.activityNow(); doing != "" {
		pending = append(pending, activityEvent(doing))
	}
	return pending
}

func (a *Agent) store() (sessions.Store, error) {
	return a.sessions.Of(a.config)
}

// Run of the session of the id, taken for this process when no process runs it: what this process's own work in the session goes
// through. A session another live process runs is refused
func (a *Agent) run(id string) (*run, error) {
	if r := a.here(id); r != nil {
		return r, nil
	}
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

// Starts the run's next turn, r.mu held. A run let go of starts none: the test and the letting go are both made under a.mu, so a turn
// never starts on a run dropped a moment before. What was queued on such a run goes on to the session's next run (carryQueue)
func (a *Agent) start(r *run) error {
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	if !a.runsHere(r) {
		a.mu.Unlock()
		a.carryQueue(r)
		return nil
	}
	r.busy, r.began = true, time.Now()
	r.publish(busyEvent(true))
	a.working.Add(1)
	a.mu.Unlock()
	go a.work(r)
	return nil
}

// Runs work the sessions leave behind, such as a title or an admission settled, in the background where Close waits for it; false, the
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

// Sessions this process runs now
func (a *Agent) held() []*run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Values(a.runs))
}

// Whether the run is of a session this process still runs, not let go of, and icebath is not closing. A run is looked for among all those
// run, as one that goes on in the session a compression continued it in is run under the new id a moment before it takes that id
func (a *Agent) holds(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() == nil && a.runsHere(r)
}

// Whether the run is among those this process runs, under any id, a.mu held
func (a *Agent) runsHere(r *run) bool {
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
	// A turn ran, so guidance that comes while none runs, such as while the session lingers after it, has no step to wait for. Guidance
	// that came before the first is read at its first step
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
		// A session let go of while its turn ran keeps what the user sent it for when it is run again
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
			// A standing goal is judged on the reply of a turn that ended well, and the agent sent on when it is not done. Never on the
			// turn of a run nobody types into, which worked on what the run sent rather than on the goal. The judging runs on the turn's
			// context, whose stop the session's Stop calls, so a gate or the judge's call ends with it
			if err == nil && ctx.Err() == nil && text.compact == nil && !text.auto {
				r.mu.Lock()
				reply := r.final
				r.mu.Unlock()
				a.afterTurn(ctx, r, reply, began)
			}
		} else if text.owed != "" {
			// A background result waits in the queue again when its turn could not begin
			a.holdBack(r, text)
		}
		a.unwant(r)
		// Only a one-shot query answered waits for its background work
		wait.done = wait.done || wait.rounds == 0 && err != nil
		r.mu.Lock()
		// The turn cut short that this one picked up has run, settled or refused, so /continue may pick it up again only once it is cut off
		// again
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
		if was := r.failed; was != failed {
			r.failed = failed
			if r.stir != nil {
				r.stir()
			}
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
		// Guidance the reply ended before its agent read, however it ended, is the next message in its place among what the user sent, so
		// nothing they typed waits for a step no reply takes. It is queued before an account that ran out holds the queue, so it is held
		// too
		ran = true
		if r.child == nil {
			a.unsteered(r)
		}
		r.mu.Unlock()
		// A turn that failed on the account the session is on says once that it ran out, and what can be done. What waits is held until the
		// account can be used again, so it does not fail on it in turn. A turn on a model a run named failed on an account of its own
		if failed && (text.wants == nil || !text.wants.routed) {
			a.exhaustedAccount(r)
		}
		if stopped {
			a.loopStopped(r, severed, cause)
		}
		stop()
	}
}

// state returns the state of the session that its windows show, with its record read once for its cost, its goal, its folder, its
// context, its owner and the start of its conversation. A record that can't be read never empties those details (I2, I3): the state then
// shows the record as last read, so a window that opens the session, or opens it again, shows what a window that never left it shows.
func (a *Agent) state(r *run) *agentv1.WatchResponse {
	var read *sessionsv1.Session
	store, err := a.store()
	if err == nil {
		read, err = store.Get(a.ctx, r.sessionID())
	}
	if err != nil {
		store = nil
	}
	r.mu.Lock()
	session := r.known
	if read != nil {
		// A record read by id has no preview, so it keeps the preview that the listing read
		if session.GetId() == read.GetId() && read.GetPreview() == "" {
			read.Preview = session.GetPreview()
		}
		session, r.known = read, read
	}
	r.mu.Unlock()
	started := a.startOf(r, store, session)
	cost := costOf(session)
	settings := a.settings(r)
	busy := settings.GetString(agentconfig.BusyInputMode)
	var route provider.Route
	var effort, model, account, speed, routeFrom string
	var fastUntil *timestamppb.Timestamp
	if recordedElsewhere(session) {
		// A session another process runs is shown on the route that process keeps on its record, none of it worked out from the settings
		// here: the provider and its account by their titles, the model, the effort and the speed its requests ask for, and why it runs there
		route = provider.Route{Provider: session.GetProvider(), Model: session.GetModel(), Account: session.GetAccount()}
		model, effort, speed, routeFrom = route.Model, session.GetEffort(), session.GetSpeed(), session.GetRouteFrom()
		if instance, ok := a.providers.Instance(settings, route.Provider); ok && route.Account != "" {
			account = accountTitle(instance, route.Account)
		}
	} else {
		// The state shows the provider and the model of the route, which no account of the provider changes, so the account is read as it
		// is kept and nothing is renewed for it
		route, effort = a.ownBy(r, a.viewing(r))
		// The model is shown as the settings it was read from write it, and the account by its title
		model = route.Model
		if instance, ok := a.providers.Instance(settings, route.Provider); ok {
			model = a.shownRoute(r, instance, route)
			if held := cmp.Or(route.Account, r.seat.AccountOn(instance.ID)); held != "" {
				account = accountTitle(instance, held)
			}
			if !r.reading && route.Model != "" && a.contexts != nil && a.contexts.Engine(r.sessionID()) == nil {
				a.openEngine(r, settings, instance, route)
			}
		}
		speed, fastUntil = a.speedState(r)
		routeFrom = r.ownStands()
	}
	used, window, estimated, compressions := a.dialOf(r, read)
	// The context engine counts this run's compressions and the store counts every compression in the conversation, so the count never
	// starts over when the session runs again, here or in another process
	if store != nil {
		if kept, err := store.CompressionCooldown(a.ctx, r.sessionID()); err == nil {
			compressions = max(compressions, kept.Compressions)
		}
	}
	title := a.providerTitle(settings, route.Provider)
	goal := shownGoal(session)
	mixture := a.mixtureOf(r)
	folder, project := a.locatedIn(session)
	_, from := a.effortOf(r, false)
	images := a.takesImages(r, settings, route)
	modelFrom, nextModel := a.modelReach(r)
	hit := cacheHit(session)
	r.mu.Lock()
	defer r.mu.Unlock()
	latency, rate := r.spent.pace()
	// The session's listing shows this provider and model while the record has neither, such as before the first model call
	r.routed = routedAs{provider: title, model: route.Model}
	// Whether it runs on the profile of the window, and whether that window may write it, is told each window as it reads the state
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_State{State: &agentv1.State{
		Started:          started,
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
		Account:          account,
		Owner:            session.GetOwner(),
		Holder:           r.holder,
		Relation:         session.GetRelation(),
		ParentId:         session.GetParentId(),
		ConversationId:   session.GetConversationId(),
		RouteFrom:        routeFrom,
	}}}
}

// Whether another live process runs the session and keeps the route it runs on on its record, which a view of it here shows as it is
func recordedElsewhere(session *sessionsv1.Session) bool {
	owner := session.GetOwner()
	return owner != nil && !owner.GetHere() && (session.GetProvider() != "" || session.GetModel() != "")
}

// Why the route the session reports as its own runs where it does, as ownBy picks that route: while a run, a mixture or the voice mode
// model has the turn, the fallback it stood on before, if any. Else why its next call runs off its own settings
func (r *run) ownStands() string {
	r.mu.Lock()
	v, mix, w := r.voice, r.mix, r.wants
	r.mu.Unlock()
	var set *failover
	switch {
	case w != nil && w.routed:
		set = w.prior
	case mix != nil:
		set = mix.prior
	case v != nil && v.bound:
		set = v.prior
	default:
		return r.stands()
	}
	if set != nil && set.active.Model != "" {
		return StandsFallback
	}
	return ""
}

// openEngine opens the context engine for a run made again, such as one taken up for a window after an earlier run was released, so its
// windows show how full its context is before its next turn. The engine is opened only while this process runs the session, under the
// lock that releasing the session takes (letGo), so a released session never keeps an engine here.
func (a *Agent) openEngine(r *run, settings *config.Config, instance provider.Instance, route provider.Route) {
	id := r.sessionID()
	unlock := a.life.owning.lock(id)
	defer unlock()
	if a.here(id) == r {
		a.engine(r, a.contextEnv(a.ctx, r, settings, instance, route, a.helpers(r, settings, route)))
	}
}

// routedAs is the provider, by its title, and the model that a session's state last showed.
type routedAs struct {
	provider, model string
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
// compressions so far. Zeros while nothing is known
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

// effort returns the effort the session's model calls ask for: the voice mode effort through a turn the user spoke, the acting model's
// effort through a mixture, otherwise the session's own effort. reasoningOf moves it onto the efforts the route's model accepts.
func (a *Agent) effort(r *run) string {
	// A subagent's own effort, otherwise what a run asks of the turn, the session's own, the effort of the model the call takes, the
	// profile's
	effort, _ := a.effortOf(r, true)
	r.mu.Lock()
	v, mix := r.voice, r.mix
	r.mu.Unlock()
	if v != nil && v.effort != "" {
		effort = v.effort
	}
	if mix != nil && mix.m.effort != "" {
		effort = mix.m.effort
	}
	return effort
}

// Effort the session is set to: a subagent's own, otherwise the session's own setting, the effort of its model by name, the profile's, what
// a run asks of the turn running aside
func (a *Agent) ownEffort(r *run) string {
	effort, _ := a.effortOf(r, false)
	return effort
}

// Stores the message at the end of the session and shows it to the windows, after every change of the transcript asked before it
func (a *Agent) append(store sessions.Store, r *run, message *sessionsv1.Message) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	r.charged(message)
	r.mu.Unlock()
	if err := store.Append(a.ctx, r.sessionID(), message); err != nil {
		if err := a.divert(r, err, message); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.shown = max(r.shown, message.GetId())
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

// publish shows the event to the session's watchers, with r.mu held. A window's watch queues what it has not taken yet in its backlog,
// however far behind it falls. Any other watcher that falls too far behind is dropped.
func (r *run) publish(event *agentv1.WatchResponse) {
	for events, behind := range r.watchers {
		if behind != nil {
			behind.add(event)
			continue
		}
		select {
		case events <- event:
		default:
			delete(r.watchers, events)
			close(events)
		}
	}
	// What the list of the sessions this process runs shows moved
	switch event.GetEvent().(type) {
	case *agentv1.WatchResponse_Busy, *agentv1.WatchResponse_State, *agentv1.WatchResponse_Approvals, *agentv1.WatchResponse_Questions,
		*agentv1.WatchResponse_Activity, *agentv1.WatchResponse_Continued, *agentv1.WatchResponse_Title, *agentv1.WatchResponse_Queue,
		*agentv1.WatchResponse_Exhausted:
		if r.stir != nil {
			r.stir()
		}
	}
}

// notify shows the notice to the windows watching the session now and keeps it for every window that opens the session later, with r.mu
// held. The notice is placed after the last message the windows were shown, because an append stores and shows a message before the
// notices given after it. It stays in the run for as long as the run lasts, and is stored with the session in the background, so the
// session's later runs, in this process or another, show it in the same place.
func (a *Agent) notify(r *run, text string) {
	after, id := r.shown, r.sessionID()
	r.notices = append(r.notices, notice{after: after, text: text})
	if !r.reading && id != "" {
		a.writeIn(&r.noting, func(ctx context.Context, store sessions.Store) {
			if err := store.Note(ctx, id, after, text); err != nil {
				log.Debug().Str("session", id).Err(err).Msg("A session's notice could not be stored")
			}
		}, false)
	}
	r.publish(noticeEvent(text))
}

// noticesOf returns the notices stored for the session, in the form a run keeps them in. When the store can't be read it returns nil, and
// the run then shows only the notices it gives itself.
func noticesOf(ctx context.Context, store sessions.Store, id string) []notice {
	stored, err := store.Notes(ctx, id)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("A session's stored notices could not be read")
		return nil
	}
	out := make([]notice, len(stored))
	for i, note := range stored {
		out[i] = notice{after: note.After, text: note.Text}
	}
	return out
}

// Places the notices given after the message the session was cut back to right after it, for a session cut back to the message of the id
// given and those before it, r.mu held
func (r *run) forget(kept int64) {
	for i := range r.notices {
		r.notices[i].after = min(r.notices[i].after, kept)
	}
	r.shown = min(r.shown, kept)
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

// deliverOwed adds the claimed result of a background delegation to the session's queue. The result is refused when this process no
// longer runs the session, so the ledger keeps it for the process that runs the session next. A result that is not late starts a reply
// after the running one. A late result waits in the queue for the user, who is shown its title in the queue and, the first time, a notice
// that says how to send it.
func (a *Agent) deliverOwed(r *run, c claimed) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.holds(r) {
		return connect.NewError(connect.CodeFailedPrecondition, "This process no longer runs the session.")
	}
	switch {
	case c.late && c.explain:
		a.notify(r, c.title+" "+lateResult)
	case c.announce:
		a.notify(r, c.title)
	}
	r.push(queued{text: c.message, notice: true, owed: c.id, title: c.title, late: c.late})
	if c.late {
		r.publishQueue()
		return nil
	}
	return a.kick(r)
}

// lateResult tells the user that a background result waits in the queue for them, after the result's title.
const lateResult = "Its result was not sent to the agent automatically. It goes with your next message, or /queue send sends it now."

// holdBack puts a background result back in the session's queue after its reply ended before the session stored the result. The result
// waits there for the user (late), so a failed reply never loses it and never starts the same failing reply again on its own. When this
// process no longer runs the session, the result goes back to the ledger for the process that runs the session next.
func (a *Agent) holdBack(r *run, q queued) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.holds(r) {
		a.async.giveBack([]string{q.owed})
		return
	}
	q.late = true
	r.place(q)
	a.notify(r, "A background result is back in the queue because its reply failed. It goes with your next message, or /queue send sends it now.")
	r.publishQueue()
}
