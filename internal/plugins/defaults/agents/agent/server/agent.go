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
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/references"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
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
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type Agent struct {
	ctx    context.Context
	cancel context.CancelFunc
	// turns numbers the user messages of every run here, so a session's prompt cache never takes a new run's message for an old one's
	turns atomic.Int64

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
	// Decides whether risky commands and actions go ahead, and keeps the prompts that wait for the user
	approvals *approvals.Approvals
	// Host of the runs nobody types into, which /bg starts its background tasks through
	runner *runs.Runner
	// Search backends. A provider's built-in search can replace the active backend
	web *web.Registry
	// Skills the profiles have. The prompts list them, and the turns hear when they change
	skills *skills.Registry
	// Compressions running now over every session
	slots chan struct{}
	// What the watchdog of the compressions and their locks tell time by, nil for real time (timing)
	clock agentClock
	// Session shells, with sandboxes that see the files in the profile's caches at their real paths
	terminal *terminal.Terminal
	// Profiles where this process already swept away old saved tool results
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
	// Lifecycle hook points the turns fire. Plugins and the user's shell hooks set callbacks on them
	hooks *hooks.Hooks
	// Chat apps the profiles connect. They say who wrote the chat message a turn answers. nil until Hears sets it
	chats *gateway.Registry
	// Saves a session's trajectory each time one of its replies ends, while the settings ask for it
	trajectories *trajectories.Trajectories
	// Counts the tokens in a session's requests with the tokenizer its model uses. nil until Counts sets it
	tokenizers *tokenizers.Tokenizers
	// Attaches what each @ reference in a user's message points to. nil until Refers sets it
	references *references.References
	// Gives the language a user reads, from profile or session settings. nil until Speaking sets it
	speak func(cfg *config.Config, told ...string) *lang.Language
	// Sessions that already ran their on_session_finalize hooks, so their end does not run them again. And the pre_command hooks waiting
	// for their turn, by session
	ended    map[string]bool
	commands map[string]*observing
	// Messages the user sent to a session released before the agent read them, by session. They wait in the queue when the session runs
	// again
	left map[string][]queued
	// Listeners that hear, while it happens, about the work the agent does unprompted in its sessions, such as agent measurements (told.go)
	hearing hearing
	// Sessions that wait for a failing provider now (ladder.go)
	outages outages
	// Whether each model accepts the images in a message without changes, from the last check (attach.go)
	seeing seeing
	// Why a profile's replies may not start while icebath is paused. nil until Pausing sets it (pause.go)
	pausing atomic.Pointer[func(profile string) string]
	// Streams that list the sessions this process runs, and hear when that list or a field in it changes (ongoing.go)
	ongoing ongoing
	// titling starts followTitles and followOwners once, the first time a session runs here
	titling sync.Once
	// Wakes the look at who owns the sessions this process runs (recheckOwners)
	rechecks chan struct{}

	mu      memlock.Lock
	runs    map[string]*run
	working sync.WaitGroup
	// Work that writes to the store, asked while icebath closes, which Close waits for before it gives the sessions up (outside). And
	// whether Close waits for no more of it, a.mu held
	closing sync.WaitGroup
	drained bool
	// Notes for the agent that go along with each session's next reply without starting a reply, such as reactions people put on replies
	// (reacted.go)
	nextNotes map[string][]string
	// Empty rows each session's requests had filled in, and whether their repeats were escalated (heals.go)
	heals heals
	// Forks of sessions that extensions started in this process, by id (forks.go)
	forks forkTable
	// One-shot calls admitted and running, by profile (oneshot.go)
	oneshots oneShots
	// Memory host, whose review of a turn the turn's end reads. nil until Remembers sets it
	memory *memory.Registry
	// Prompt caches of the sessions this process runs: their clocks, keep-alives and cache edges (cache.go). nil for an agent Register did
	// not make
	cache *promptcache.Host
	// Hears where each reply's request stopped extending the one answered before it, such as what measures the agent (cache.go)
	diverging atomic.Pointer[func(Diverged)]
}

// Remembers takes the memory host, whose review of each turn the turn's end reports
func (a *Agent) Remembers(host *memory.Registry) {
	a.memory = host
}

type run struct {
	// Session id the run serves. A compression that continues the conversation in a new session moves the run to the new id
	session atomic.Pointer[string]

	mu memlock.Lock
	// watchers maps each watcher's channel to its backlog. A window's watch has a backlog. Any other watcher has nil and is dropped once it
	// falls behind
	watchers map[chan *agentv1.WatchResponse]*backlog
	// The window holding the session, empty when the server itself or nobody holds it. The surface that has the session now. The title its
	// windows last received. All three are read and written with r.mu held
	holder, surface, title string
	// Provider account the session is on. Its requests keep using it while the account choice allows
	seat *credentials.Seat
	// Data use limits of the content the run's model requests carried so far, which what follows a run is told with its steps. r.mu held
	uses []string
	// Held while a transcript change is written and its event published, and while a window reads the transcript as it starts to watch,
	// so the window misses nothing and receives nothing twice. Never taken with mu held
	writing sync.Mutex
	// Admission writes for the session, made in order outside its locks (admit.go)
	ledger ledger
	// Who the session's inputs are admitted for when nothing names their sender: the sender of the last message an entrance took, such as
	// a chat app or a window, empty until one did (admit.go). r.mu held
	principal authority.Principal
	// The claim resume made in the admission ledger for the turn cut short that runs next, which that turn settles. nil while none waits
	// (enter.go). r.mu held
	reclaimed *turnClaim
	// The claim in the admission ledger the running turn settles, whose row the turn's user message names. nil while no turn runs or the
	// running turn has no claim (enter.go). r.mu held
	claimed *turnClaim
	// The receipt stream of the execution the running root turn runs as, which the turn's writes go through. nil while no root turn runs,
	// for a turn cut short that resume took again, whose execution Reclaim reserved with a secret no process holds, and for a turn whose
	// stream the store could not open (enter.go). r.mu held
	stream *workers.Stream
	// The lease the running root turn holds on its conversation, whose holder the turn's transcript writes name. nil while no root turn
	// runs or the turn runs without one (enter.go). r.mu held
	lease *turnLease
	// What the next turn starts with, which work sets from the message it takes and enter reads as the turn starts: the kind of execution
	// the turn runs as and the member check of the room its message is admitted behind (enter.go). r.mu held
	entering turnEntry
	// The kind of execution of the turns that a run's command starts while the run follows them, empty while no run follows a command
	// (drive.go). r.mu held
	worker workers.Kind
	// Ends the execution of the last root turn whose end did not land as the turn ended. The next root turn runs it before it starts. nil
	// while there is none (enter.go). r.mu held
	unfinished func(ctx context.Context) error
	// The session was told what the shell of its client means for it, under mu
	greeted bool
	// A turn cut short holds the session's queue, so no turn of an admitted input starts until a wait sees it resolved (admit.go). r.mu
	// held
	awaiting bool
	// Highest message id shown to the windows. A new notice is placed after that message
	shown int64
	// The agent already heard about checkpoints restored in the session's folder up to this time (restored.go)
	restored time.Time
	// Tells the streams listing the sessions this process runs that one session changed
	stir  func()
	queue []queued
	// Why the queued messages are held out of line, empty while they go in order. And the provider with the used-up account they wait
	// on, empty when the hold has another reason
	held, heldOn string
	// Last number given out in the order shared by the queue and the steering
	seq   int
	again bool
	busy  bool
	// When the reply running began
	began time.Time
	stop  context.CancelFunc
	// Why something outside stopped the running reply, in the words agent_loop_stopped uses, empty while nothing stopped it. And the turn
	// the stop ended, in the state it ended in (stopped.go)
	halt      string
	severed   hooks.Turn
	text      strings.Builder
	reasoning strings.Builder
	// Model calls the running turn made so far, and the limit on them, 0 when unlimited. The model its last call asked for, and the model
	// the provider said answered it, empty when the provider did not report it (turn.go). A window shows both
	step, steps   int
	asked, served string
	// Questions the clarify tool waits on the user for, and where their outcome goes once settled
	questions *agentv1.Questions
	settled   chan string
	// Runs the rest of a bare command typed in a chat app, which asked a question there in place of a list, with the answer to that
	// question. It waits like the questions above, with no outcome to settle. nil while the questions belong to the clarify tool (picks.go)
	picked func(ctx context.Context, answer string) (string, error)
	// The profile the session runs on, with the provider, model and effort it uses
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
	// beganAt is when the session's conversation began, read once because it never changes. routed is the provider title and model that
	// its state last showed, which its listing shows while its record has no model or provider. Both are read and written with r.mu held
	beganAt *timestamppb.Timestamp
	// What started the run when icebath started it rather than a person: one of the approvals.Started values, empty for a person's run
	started string
	// Person whose chat message started the running turn, empty for a window or once another sender joins
	asker approvals.Asker
	// True when the running turn was submitted from a window while a window that can answer prompts is attached
	viewer bool
	routed routedAs
	// Size of its context as last worked out, and the inputs that size came from (phases.go)
	sized sizing
	// Where the dial's last size of the context comes from, as contextSource names it
	sizedSource string
	// The session's system prompt, built on its first turn and kept until the inputs it was built from change
	system *system
	// Text that prompt sections keep while the session lives, such as the workspace snapshot
	kept map[string]string
	// The user sent a message while the reply ran, so a long running tool moves its work to the background
	yield atomic.Bool
	// Windows watching the session, admissions for its queued messages, and when the session is released
	life runLife
	// A command asked this process to release the session once the command's note is out, such as a handoff to a chat app served by
	// another icebath, which takes the session up
	released atomic.Bool
	// The run was released only because nothing kept it here. A message queued on it after that, numbered past unkeptSeq, moves to the
	// session's next run. r.mu held
	unkept    bool
	unkeptSeq int
	// The session answers a one-shot run's single query, so it waits for its background work before it ends
	oneshot bool
	// delegated marks a subagent session, which the per-profile limit leaves out.
	delegated bool
	// The client that sent the last message waits only for that message's turn, like a query run from the command line. No one answers the
	// turn's prompts, and nothing remains to send the session after it
	finite atomic.Bool
	// An icebath turn started the client that sent the last message, such as a command of the terminal tool, so the prompts of its turn
	// are not a person's
	launched atomic.Bool
	// The client's shell, frozen from the session's first message. nil when that message came without a shell
	client *tools.Client
	// Session settings layered on top of its profile settings, such as values a command line launch asked for, and the skills its prompt
	// loads. nil when there are none
	overrides *sessions.Overrides
	skills    []string
	// Requests a run makes for the running turn in a session the run did not create. The turn's settings and prompt apply them. nil when
	// there are none
	wants *wants
	// Files the running turn wrote to, which verify on stop asks about before the turn ends
	edited []string
	// File edits that failed in the running turn and were not fixed since. The reply gets a footer listing them (unmade.go). nil outside
	// a turn
	unmade *footer.Record
	// Model usage that the session's own model calls took since its last stored reply. The agent's next reply records it (spent.go)
	owing *sessionsv1.Usage
	// Fallback chain model the session runs on while its main model fails, nil while it runs on the main model
	failover *failover
	// Model usage that its model calls took since the session was opened here
	spent spent
	// Background tasks it started with /background that still run (background.go)
	background int
	// The call count when the running turn began, which separates the calls made by this turn
	turnCalls int
	// Output tokens its own model calls had written when the turn began
	turnOutput int64
	// How its context is kept within the model's window
	cx compaction
	// Guidance for the running reply, read at the agent's next step. For the session's own agent it comes from the user. For a subagent it
	// comes from the user, the agent that delegated to it, or icebath
	steering []*steer
	// The subagent task the session runs, nil when the session is not a subagent
	child *child
	// Subagents the session's one-shot run started so far
	spawned int
	// Provider, account and reset time of the last exhausted account reported to the session's windows, so each account is reported once
	// until it resets
	exhausted string
	// The last exhausted account notice sent to the windows, sent again to a window that opens while the session waits on that account
	limit *agentv1.AccountExhausted
	// The session's last model request activity and when it happened, for its liveness. And the line its windows show in place while the
	// request waits
	doing   string
	touched time.Time
	wait    string
	// when an activity stamp of the run last reached the store, under mu
	stamped time.Time
	// The progress of the run's turns, which the liveness watchdog of a root turn reads (liveness.go)
	progress progress
	// The row of the background result that work stored before the running turn began (land), which the turn's own message takes in place
	// of a second copy (adopt). nil while there is none. r.mu held
	landed *sessionsv1.Message
	// Newest line on the profile's Bot Desktop since the last message, told with the next one
	screen string
	// Route and effort for the turn the user spoke, nil outside such a turn. And whether the session already warned that the voice mode
	// model could not be used
	voice       *voiceTurn
	warnedVoice bool
	// The user cut a spoken reply off, which the next message queued tells the model
	cut bool
	// The reply the last turn ended with, which the goal judge reads. And whether a watch waits for the session's parked goal to resume
	final     string
	goalWatch bool
	// The last turn used up every model call it may make and was asked to sum up its work, which the run that sent its message hears
	usedUp bool
	// The last turn failed, which the list of the sessions this process runs shows until the next one ends well
	failed bool
	// Serializes changes to the session's standing goal. Taken before mu, never while mu is held
	goalMu sync.Mutex
	// The mixture of agents the running reply goes through, nil when there is none
	mix *mixing
	// Attaches the @ references in guidance the user sends while the reply runs, the way the running turn attaches them, and returns what
	// each one attached. nil outside a turn
	referring func(written string) (string, []*sessionsv1.Attachment, error)
	// The last request the session's turn sent its model, and the route it took. A side question reuses them so the provider's prompt cache
	// stays warm. nil before the session's first request in this process
	sent *sentRequest
	// The provider cache scope its requests share, with the session it was read for (scope.go)
	scoped scoping
	// Until when its requests ask for the fast tier under automatic or first reply speed, and the models where the provider refused the
	// faster tier for the session's account (speed.go)
	speed speeding
	// The one-time pick for the user's next reply that the running reply took up, with the fallback state saved while it lasts (once.go).
	// nil when there is none
	once *onceTaken
	// Whether the provider's answer to the call in flight was told as it opened, so its headers are not read twice
	opened bool
	// Id of the running turn, the row of its user message and why it ended, which the turn's end reports. Empty and 0 outside a turn
	turnID   string
	turnRow  int64
	turnExit string
	// What the session keeps of the turns that failed because it outgrew the model's context window: the hand-over a chat that starts
	// over waits on, which holds every turn back, and the retries of the active goal (outgrown.go). r.mu held
	outgrown outgrowth
	// Turns a person started in the session, which key the keep-alive budget of its prompt cache
	userTurns int64
	// Closed while no reply runs and made anew as one starts (markBusy), r.mu held. idled gives it
	idle chan struct{}
	// What the recovery rungs of the running turn tried so far (settle.go)
	recovery recoveryState
	// Reply text held back from the windows while it may still be an echo of a compaction handoff (stream.go)
	hold hold
	// Token of the stream attempt allowed to write the reply, so the late pieces of a superseded attempt are dropped (stream.go)
	writer atomic.Uint64
	// Tool definitions the session's requests are pinned to, nil before the first request pins them (toolpin.go)
	pin *toolPin
	// Notes about plugins that went live while the session runs, each delivered once with the next tool result or message (livenotes.go)
	live []liveNote
	// The running turn answers a warning the windows hide, so its reply stays out of them too
	muted bool
	// Guidance that stops the model request in flight and starts the step again with it, nil while none waits (redirect.go)
	redirect *redirect
	// Cancels the model request in flight, nil while none runs
	request context.CancelFunc
	// Tag of the extension fork the session runs as, which its usage and its cache scope carry. Empty for any other session
	forkTag string
	// Forks the session's extensions started from it, by id (forks.go)
	forks map[string]*fork
	// The prompt cache event of the newest reply that read or wrote the cache, nil for one that changed nothing, and where that reply's
	// request stopped extending the one answered before it, which the reply's usage takes (cache.go). r.mu held
	clock    *promptcache.Event
	diverged string
	// A turn holds the prompt cache's edge off from its start until its end, and the session whose stored clock the run's chat took
	// (cache.go). r.mu held
	cacheTurn     bool
	restoredClock string
}

// markBusy sets whether a reply runs in the session and keeps the idle signal in step with it, r.mu held: a reply that starts makes
// the signal anew, and a reply that ends closes it
func (r *run) markBusy(busy bool) {
	r.busy = busy
	running := r.idle != nil
	if running {
		select {
		case <-r.idle:
			running = false
		default:
		}
	}
	switch {
	case busy && !running:
		r.idle = make(chan struct{})
	case !busy && running:
		close(r.idle)
	}
}

// idled returns a channel that is closed while no reply runs in the session, and closes once the running reply ends
func (r *run) idled() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idle == nil {
		// A run starts idle
		r.idle = make(chan struct{})
		if !r.busy {
			close(r.idle)
		}
	}
	return r.idle
}

// Records what the session's model request is doing now, which a subagent's liveness counts as progress
func (r *run) touch(doing string) {
	r.mu.Lock()
	r.doing, r.touched = doing, time.Now()
	c := r.child
	r.mu.Unlock()
	r.progress.stamp()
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
	shown := r.activityNow()
	r.wait = text
	// Only a change of what the windows see goes out, such as none while a compaction's line or a muted turn's silence stands over the wait
	if now := r.activityNow(); now != shown {
		r.publish(activityEvent(now))
	}
}

// activityNow returns what the session does besides its reply, r.mu held: compacting its context while that runs, otherwise what its
// model request waits on, and empty for neither.
func (r *run) activityNow() string {
	// What a muted turn does reaches no window and no listing of the sessions (muted.go)
	if r.muted {
		return ""
	}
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

// The subagent task the session runs, nil when the session is not a subagent
func (r *run) subagent() *child {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.child
}

// The session id the run serves now
func (r *run) sessionID() string {
	if id := r.session.Load(); id != nil {
		return *id
	}
	return ""
}

// The window holding the session, empty when the server itself or nobody holds it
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

// Mark that starts a session note about a refusal
const refusedMark = "✗ "

// Why a command was refused, worded for a session note in the language the context speaks: the refusal mark, then the message a service
// gave without its code
func refused(ctx context.Context, err error) string {
	return refusedMark + rpcerr.Reason(ctx, err)
}

// Speaking sets the source of the language each session speaks to its users. It takes the session settings, where a language the
// session chose wins over the profile choice
func (a *Agent) Speaking(speak func(cfg *config.Config, told ...string) *lang.Language) {
	a.speak = speak
}

// speaking returns the context with a language for the session's work. A context that carries a language keeps it. Any other context,
// such as one from a code editor or a scheduled run, takes the language the session settings choose. r.mu is not held
func (a *Agent) speaking(ctx context.Context, r *run) context.Context {
	if _, ok := lang.Spoken(ctx); ok || a.speak == nil {
		return ctx
	}
	return lang.With(ctx, a.speak(a.ownSettings(r)))
}

// The error for a provider that the profile does not have
func noProvider(profile, name string) error {
	return fmt.Errorf("The profile %s has no provider named %s. /providers adds it, and /model picks another.", profile, name)
}

func (a *Agent) Close() error {
	// The running subagents of this process read as stopped by the shutdown, which a later process resumes, however their runs end
	a.markShutdown(a.ctx)
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	// The keep-alives and cache edge actions under way end first, with no lock held that they take
	if a.cache != nil {
		a.cache.Close()
	}
	// Retries armed for accounts stay in their file, taken over by the process that next runs their sessions
	a.waits.mu.Lock()
	for id, timer := range a.waits.timers {
		timer.Stop()
		delete(a.waits.timers, id)
	}
	a.waits.mu.Unlock()
	a.working.Wait()
	// The writes the sessions asked while icebath closed land before the sessions are given up
	a.mu.Lock()
	a.drained = true
	a.mu.Unlock()
	a.closing.Wait()
	a.shutdown()
	return nil
}

func (a *Agent) Send(ctx context.Context, id, text string) error {
	return a.Message(ctx, id, text, false, false)
}

// Handles a message the user sent: runs it as a command, or queues it, steers the reply with it or stops the reply, following the
// settings. A message spoken in voice mode runs its turn on the voice mode model. When the user cut a spoken reply off before sending
// it, the next queued message tells the model
func (a *Agent) Message(ctx context.Context, id, text string, voice, interrupted bool) error {
	return a.message(ctx, id, text, voice, interrupted, nil, "")
}

// Handles a message sent from a window. Known lists the commands the window answers itself, so a mistyped command is answered with the
// nearest match among them too. Surface is where the window shows the session, and it takes the session up. Both are empty when no
// window sent the message
func (a *Agent) message(ctx context.Context, id, text string, voice, interrupted bool, known []string, surface string) error {
	return a.wrote(ctx, id, writing{text: text, voice: voice, interrupted: interrupted, known: known, surface: surface,
		byline: byline{author: authorOf(ctx)}})
}

// A message a user sent and how it arrived, from a window, a chat app or a code editor
type writing struct {
	text string
	// Spoken in voice mode, so its turn runs on the voice mode model. Sent after the user cut a spoken reply off, which the next message
	// queued tells the model
	voice, interrupted bool
	// The commands that the window answers itself, so a mistyped command is answered with the nearest match among them too. nil when
	// there are none
	known []string
	// The same commands in the form a chat app reports them. A command that lists the commands adds them to the server commands. nil
	// from a window, which lists its own commands
	answered []slash.Command
	// The commands the user may run where they wrote, when a chat app limits them. A command that lists the commands lists only these.
	// nil when the user may run every command
	commands []string
	// It came from a chat app, which shows session questions as choices to pick, so a bare command asks there for the value it takes
	picks bool
	// Images sent to the model with it, such as images in a chat app message
	media []*sessionsv1.Media
	// How soon after the running reply began the message waits for that reply, when the settings would stop the reply. 0 means it never
	// waits
	grace time.Duration
	// Platform id for the chat app the user wrote in, empty when the message was typed in a window
	platform string
	// It can wait: it is queued behind the running reply regardless of the settings
	waits bool
	// Ticket that hears about the turn the message starts, nil when nothing waits on that turn
	turn *ticket
	// The surface the user wrote on, such as tui, a chat app or acp. It takes the session up. Empty when no user wrote the message from a
	// surface, such as a message a feature sends
	surface string
	// The message exactly as typed, with long pastes folded into chips, kept for display. Empty when no paste was folded
	chipped string
	// Person whose chat message started the turn, zero for a window or another source
	asker approvals.Asker
	// Who wrote it, as the entrance that took it names them, such as a relay sending for a bot or a chat app's user, and in what words
	// besides its text, as a chat app gives them. Zero when nothing named an author
	byline
}

// Moves the session to the surface a user wrote on when another surface had it, like a chat app taking up a session it continues. Later
// turns carry that surface's hints, tools and approvals, until a user writes from another surface. The surface the session was made on
// never changes. An empty surface changes nothing, because a run never takes a session up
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

// Points the run at the surface that has its session now, matching the record. A session held by a chat app, an editor or a run belongs
// to the server, so the window that held it no longer writes it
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
	// Commands and refusals speak the request's language, or the session language when the request does not carry one
	ctx = a.speaking(ctx, r)
	text := strings.TrimSpace(message.text)
	if text == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Your message is empty. Type something to send.")
	}
	if err := a.takeUp(ctx, r, message.surface); err != nil {
		return err
	}
	line, _, _ := strings.Cut(text, "\n")
	word, _, _ := strings.Cut(line, " ")
	// A command runs on the session's own settings, or on the settings the sending run asks for its turns, and never on settings that
	// another run asked for a running turn
	settings := a.settingsWith(r, wantsOf(ctx))
	if command, argument, ok := a.slash.Command(settings, text); ok {
		// The pre_command hooks see the command before it runs, and may refuse it, answer it themselves or turn it into another command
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
				// When the session folder can't be read, the project commands are left out of the suggestions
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
		a.approvals.Bind(consent, approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load(),
			Launched: r.launched.Load()})
		ctx = packages.WithConsent(ctx, tools.ConsentOf(consent))
		ctx = context.WithValue(ctx, sentByKey{}, sentBy{asker: message.asker, author: message.author, platform: message.platform,
			window: !message.picks && message.surface != ""})
		note, err := command.Run(ctx, &slash.Call{SessionID: id, Argument: argument, Cwd: session.GetDirectory(), Platform: platformOf(session),
			Config: settings, Commands: message.commands, Answered: message.answered, Picks: message.picks})
		if err != nil {
			note = refused(ctx, err)
		}
		if note != "" {
			a.tell(r, echo(line)+"\n\n"+note)
		}
		// A command that gives the session to another icebath releases it here once its note is out. The windows keep viewing the session
		if r.released.Swap(false) {
			a.close(r, "")
		}
		return nil
	}
	if named.MatchString(word) {
		// When the session folder can't be read, the project commands are left out of the suggestions
		folder, _ := a.sessionDir(ctx, r)
		unknown := a.unknownCommand(settings, folder, word, message.known)
		r.mu.Lock()
		defer r.mu.Unlock()
		// A cut spoken reply is told with the next message the agent reads, past a mistyped command
		r.cut = r.cut || message.interrupted
		a.notify(r, echo(line)+"\n\n"+unknown)
		return nil
	}
	// A message the terminal app sends to a session with no model goes back unsent, so the window opens the Model step with it kept
	if message.surface == "tui" {
		if why := a.modelless(r, settings); why != "" {
			return connect.NewError(connect.CodeFailedPrecondition, why).WithDetail(&connect.ErrorDetail{Type: agentconfig.NeedsModel})
		}
		// A message to a session whose provider is not set up, signed out, out of credit or waiting out a limit goes back unsent with why
		if refusal := a.unready(ctx, r, settings); refusal != nil {
			return refusal
		}
	}
	// A turn cut short when icebath stopped holds the session until it is picked up or dropped. The store is read before the run's lock
	block := a.blocked(ctx, r)
	r.mu.Lock()
	// A cut spoken reply is told with the next message the agent reads, queued, steered or correcting the reply, past a refusal
	r.cut = r.cut || message.interrupted
	// The session's inputs are admitted for whoever wrote last from a surface, such as a chat app or a window
	if principal := a.principalFor(message); principal != "" {
		r.principal = principal
	}
	if block != nil {
		a.notify(r, echo(line)+"\n\n"+refused(ctx, block))
		r.mu.Unlock()
		return nil
	}
	// A message sent while the reply runs steers it, is queued, or stops it to go now, following the session's settings. The session queue
	// shows where the message is until the agent reads it
	mode := agentconfig.BusyQueue
	if r.busy {
		busied := a.config.In(r.profile).With(r.overrides.Layer())
		mode = busied.GetString(agentconfig.BusyInputMode)
		// A chat app message follows the Chat while busy setting, unless /busy set a value for the session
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
		if a.steerAll(ctx, r, text, message.voice, message.platform, message.asker.ID, message.byline) {
			r.mu.Lock()
			defer r.mu.Unlock()
			a.notify(r, steeredNote(text))
			return nil
		}
		// The reply ended meanwhile, so the message starts the next one
		r.mu.Lock()
	}
	// A message that would stop the reply corrects it instead: the model request in flight stops alone and its step starts again with the
	// message, or the message is read at the next step while no request is in flight. The reply stops only when no correction is taken
	if mode == agentconfig.BusyInterrupt && len(message.media) == 0 {
		r.mu.Unlock()
		if a.redirect(ctx, r, text, message.voice, message.platform, message.asker.ID, message.byline) {
			return nil
		}
		r.mu.Lock()
	}
	r.release()
	// A message that can wait adds nothing to one already waiting that says the same, such as a second hint that something waits
	// elsewhere: the one that waits stands for both
	if message.waits && len(message.media) == 0 && slices.ContainsFunc(r.queue, func(q queued) bool { return q.mine() && q.text == text && len(q.media) == 0 }) {
		defer r.mu.Unlock()
		return a.kick(r)
	}
	principal := a.principalOf(r)
	r.mu.Unlock()
	// The message is admitted before it queues, outside the run's lock, so a refusal of the admission ledger, such as a full queue,
	// reaches the person who sent it in their words. A message the store could not record queues all the same and runs without its row
	admission, err := a.admitNow(r, principal, "", text, nil, nil, message.byline)
	var said string
	switch {
	case err != nil && refusedFor(err):
		said = a.turnRefusal(ctx, r, err).Error()
		r.ledger.forget(admission)
	case err != nil:
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record the message sent to the session")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if said != "" {
		a.notify(r, echo(line)+"\n\n"+refusedMark+said)
		return nil
	}
	q := r.said(text, message.voice)
	q.media, q.platform, q.ticket, q.chipped, q.asker = message.media, message.platform, message.turn, message.chipped, message.asker
	// The turn the message starts names who wrote it, the turn's own and never the one before it, and a chat app's message shows, and is
	// read by the hooks and memory, as its user wrote it, without what the chat put above it for the model
	q.byline = message.byline
	q.display = cmp.Or(message.written, q.display)
	q.viewer = !message.picks && message.surface != "" && len(r.life.clients) > 0
	r.push(q.admitted(admission))
	r.publishQueue()
	if !r.busy {
		return a.kick(r)
	}
	r.yield.Store(true)
	if mode == agentconfig.BusyInterrupt && r.halts(hooks.StopInterrupted) {
		a.notify(r, agentlaunch.Stopping)
		return nil
	}
	a.notify(r, agentlaunch.Queued)
	return nil
}

// Stops the running reply in the session. When no process runs the session, there is no reply to stop. When another live process runs
// it, the stop is refused, because only that process can stop it
func (a *Agent) Stop(id string) error {
	r := a.here(id)
	if r == nil {
		return a.elsewhere(id)
	}
	r.mu.Lock()
	r.halts(hooks.StopAsked)
	r.mu.Unlock()
	// The stop reaches the forks the session's extensions run in the background, as it reaches its subagents
	a.stopForks(r)
	return nil
}

// The run this process has now for the session id, nil when there is none. Nothing is taken
func (a *Agent) here(id string) *run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runs[id]
}

// The error refusing a change to a session that another live process runs, nil when no other process runs it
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

// A run was released before the window that asked to watch it joined its watchers, so the window received nothing
var errUnwatched = errors.New("the session was released before the window could attach to it")

// watch shows the window the run's session: first its current state, then everything it does, until the window or icebath stops. The
// messages up to the id after, and the first noted notices, were shown already, so they are not shown again. A window that falls behind,
// such as one with a terminal that stopped reading for a while, is never dropped: what the window has not taken yet waits in its backlog.
func (a *Agent) watch(ctx context.Context, r *run, client string, after int64, noted int,
	deliver func(*agentv1.WatchResponse) error) error {
	// The state each window reads says whether the session runs on the window's profile, which stays empty when a watcher leaves the
	// profile out, and whether that window may write the session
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
	// A run released before the window joined its watchers sends it nothing more, so the window watches the session again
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

// Reads the session transcript for a window that starts watching, and calls take with it under the run's lock, where the window joins
// the watchers. No transcript change is written or published meanwhile, so the events sent to the window continue right after what it
// was shown, and nothing is lost or sent twice. The id function gives the session to read
func (a *Agent) replayed(ctx context.Context, r *run, store sessions.Store, id func() string, take func(messages []*sessionsv1.Message)) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	// The window is shown what a window that views the session from the store is shown (view): the messages of its earlier segments too
	// while its lineage is within the reopen limit (lineageWhole), each once with its reactions
	lineage, err := store.ResumeLineage(ctx, id())
	if err != nil {
		return err
	}
	whole, err := a.lineageWhole(ctx, store, id(), lineage)
	if err != nil {
		return err
	}
	messages, err := store.Conversation(ctx, id(), sessions.Display, whole)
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
	// The title event goes out even while the session has no title, because a window takes its title only from Title events
	pending := []*agentv1.WatchResponse{state, {Event: &agentv1.WatchResponse_Title{Title: r.title}}}
	noted = min(max(noted, 0), len(r.notices))
	cfg := a.config.In(r.profile)
	for _, message := range messages {
		for ; noted < len(r.notices) && r.notices[noted].after < message.GetId(); noted++ {
			pending = append(pending, noticeEvent(r.notices[noted].text))
		}
		pending = append(pending, messageEvent(a.showMessage(cfg, message)))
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
	// What a muted turn streams reaches no window, one that opens while it runs included (muted.go)
	if r.text.Len()+r.reasoning.Len() > 0 && !r.muted {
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

// The run for the session id, taken for this process when no process runs it. This process does all its own work in the session
// through it. A session another live process runs is refused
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

// The profile the session runs on
func (r *run) profileName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profile
}

// The settings the session runs with: its profile settings, its own settings on top, and on top of both the settings a run asks for the
// running turn
func (a *Agent) settings(r *run) *config.Config {
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	return a.settingsWith(r, w)
}

// The session settings with the settings a run asks for a turn on top. A nil w gives the session settings only
func (a *Agent) settingsWith(r *run, w *wants) *config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	overrides := r.overrides
	if w != nil {
		overrides = overrides.Merge(w.settings, nil)
	}
	return a.config.In(r.profile).With(overrides.Layer())
}

// The session's own settings without the settings a run asks for the running turn, for what the session reports and keeps as its own
func (a *Agent) ownSettings(r *run) *config.Config {
	return a.settingsWith(r, nil)
}

// Starts the run's next turn, r.mu held. A released run starts nothing: the check and the release both happen under a.mu, so a turn
// never starts on a run dropped a moment before. Messages queued on such a run move to the session's next run (carryQueue)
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
	r.markBusy(true)
	r.began = time.Now()
	r.publish(busyEvent(true))
	a.working.Add(1)
	a.mu.Unlock()
	go a.work(r)
	return nil
}

// Runs work the sessions leave behind, such as a title or a settled admission, in the background where Close waits for it. It returns
// false without starting the work once the agent is closing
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

// outside runs work that writes to the store away from every in-memory lock: in the background where Close waits for it (aside). While
// icebath closes it runs at once in a caller that holds no memlock, and otherwise in the background where Close waits for it before it
// gives the sessions up. It returns false without running the work once Close waits for none and the caller holds a memlock
func (a *Agent) outside(work func()) bool {
	if a.aside(work) {
		return true
	}
	if len(memlock.Held()) == 0 {
		work()
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.drained {
		return false
	}
	a.closing.Add(1)
	go func() {
		defer a.closing.Done()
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

// Whether this process still runs the run's session, without releasing it, and icebath is not closing. The run is searched for among
// all runs, because a run that continues in a new session after a compression is stored under the new id a moment before it takes that
// id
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

// startable reports whether the message can start its turn now: a hold lets it go, and no turn cut short holds an admitted message back
// (awaitResolved). r.mu held
func (r *run) startable(q queued) bool {
	return r.goes(q) && (!r.awaiting || q.admission == "")
}

// runnable reports whether the session has a turn to start now: the turn cut short going on, otherwise a message that can start. r.mu held
func (r *run) runnable() bool {
	return !r.heldOver() && (r.again || slices.ContainsFunc(r.queue, r.startable))
}

func (a *Agent) work(r *run) {
	defer a.working.Done()
	var wait lingering
	// A turn ran, so guidance that comes while none runs, such as while the session lingers after it, has no step to wait for. Guidance
	// that came before the first is read at its first step
	ran := false
	for {
		r.mu.Lock()
		// A background result stored before the last turn and never taken by it stays where it is, and no later message takes its row
		r.landed = nil
		if r.child == nil && ran {
			a.unsteered(r)
		}
		if !r.runnable() && a.ctx.Err() == nil && wait.due(r) {
			r.mu.Unlock()
			if a.linger(r, &wait) {
				continue
			}
			r.mu.Lock()
		}
		// A session released while its turn ran keeps the messages the user sent it, for its next run
		dropped := !a.holds(r)
		if !r.runnable() || dropped {
			if dropped && a.ctx.Err() == nil {
				a.leave(r)
			}
			// A turn cut short that resume took again and that this run no longer runs is cut short again, so /continue picks it up later
			resumed := ""
			if dropped && r.again {
				resumed = r.life.resumed
				r.again, r.life.resumed, r.life.resuming = false, "", ""
			}
			r.markBusy(false)
			r.wait = ""
			r.started, r.asker, r.viewer = "", approvals.Asker{}, false
			r.publish(busyEvent(false))
			r.mu.Unlock()
			a.unstarted(r, resumed)
			return
		}
		text, admission := queued{}, ""
		if r.again {
			r.again, admission, r.life.resumed = false, r.life.resumed, ""
			// A turn cut short that a run's message began takes what that run asked of its turn again, and names who wrote its input again
			if c := r.reclaimed; c != nil && c.key == admission {
				if c.wants != nil {
					text.wants, text.auto = c.wants, true
				}
				text.author = c.author
			}
		} else {
			// The first message allowed to go, skipping messages a hold keeps out of line and, while a turn cut short holds the queue, the
			// admitted ones
			at := slices.IndexFunc(r.queue, r.startable)
			text = r.queue[at]
			r.queue = slices.Delete(r.queue, at, at+1)
			admission = text.admission
			r.publishQueue()
		}
		principal := a.principalOf(r)
		// The turn's execution takes the kind the run that sent the message asks for, and its claim runs the member check of the room the
		// message is admitted behind
		r.entering = turnEntry{kind: r.worker, hosted: text.hosted}
		if text.ticket != nil && text.ticket.worker != "" {
			r.entering.kind = text.ticket.worker
		}
		ctx, stop := context.WithCancel(a.ctx)
		if text.scope != nil {
			ctx = text.scope(ctx)
		}
		// usedUp and turnCalls describe one turn, so each turn resets them
		r.stop, r.usedUp, r.turnCalls, r.turnOutput = stop, false, r.spent.calls, r.spent.Output
		r.halt, r.severed = "", hooks.Turn{}
		r.turnID, r.turnRow, r.turnExit = "", 0, ""
		r.started, r.asker, r.viewer = text.started, text.asker, text.viewer
		// The request the session sent last before the turn, which tells a request of the turn's own apart from it
		before := r.sent
		if text.ticket != nil {
			text.ticket.began(stop)
		}
		r.mu.Unlock()
		// A message that continues toward the goal is dropped when the goal was reached, paused, cleared or parked after the message was
		// queued
		if text.goal && !a.goalGoes(ctx, r) {
			a.settleAdmission(r, admission)
			stop()
			continue
		}
		// A background result lands in the session once, before its turn takes the conversation. One that the session has and answered
		// starts no turn
		if text.owed != "" && !a.land(ctx, r, text) {
			stop()
			continue
		}
		// A run's message whose turn takes the run's settings is admitted as its turn begins, with those settings in its payload, so the
		// turn continues with them when it is cut short. It is admitted for the sender and under the request id its run gives, else for
		// the run's sender under a new id, behind the member check of a room that sent it. What the admission ledger answered reaches the
		// claim of the turn
		if admission == "" && text.wants != nil && text.compact == nil && !text.notice && text.owed == "" {
			key, err := a.admitNow(r, cmp.Or(text.principal, principal), text.request, text.text, text.wants, text.hosted, text.byline)
			if err != nil && !refusedFor(err) {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record the message a run sent to the session")
			}
			admission = key
		}
		// The settings a run asks for its message's turn apply to that turn only
		if text.wants != nil {
			a.want(r, text.wants)
		}
		began := time.Now()
		finish, err := a.enter(ctx, r, admission)
		if err != nil && waitsBehindCut(err) && text.ticket == nil {
			// The message waits in its place in the queue behind the turn cut short, under the row it was admitted with, its sender told why,
			// and goes once that turn is resolved
			a.unwant(r)
			stop()
			r.mu.Lock()
			r.place(text.admitted(admission))
			r.publishQueue()
			a.notify(r, refusedMark+err.Error())
			r.mu.Unlock()
			a.awaitResolved(r)
			continue
		}
		if err != nil && blocking(err) {
			// A message something waits on ends with the refusal, and its input leaves the queue
			a.settleAdmission(r, admission)
		}
		// The turn's id, the row of its user message and why it ended, read before its settlement takes them off the run
		turn, row, exit := "", int64(0), ""
		// What the end of the turn tells besides its reply, and the words a failed turn ends with, worked out once: the claim's settlement
		// keeps them in the turn's result, and the windows and whatever waited for the turn hear the same
		var report endReport
		var told error
		var signIn *agentv1.SignIn
		known := false
		// Whether something stopped the turn, read once, so its settlement and every reader of its end agree on it
		stopped := false
		if err == nil {
			if text.compact != nil {
				err = a.compactNow(ctx, r, text.compact)
			} else {
				err = a.turn(ctx, r, text)
			}
			stopped = ctx.Err() != nil
			r.mu.Lock()
			turn, row, exit = r.turnID, r.turnRow, r.turnExit
			// What follows a muted turn that ended well is no part of it. The failure of one that failed is told below as muted as the turn
			r.muted = r.muted && err != nil
			// A turn that failed because the session outgrew the model's context window holds the session for the chat that starts over
			a.outgrew(r, text, exit, err)
			r.mu.Unlock()
			report, known = a.reported(r, err, stopped, exit, before), true
			r.mu.Lock()
			told, signIn = a.toldOf(r, err, stopped, exit, report)
			if c := r.claimed; c != nil {
				c.kept.reason, c.kept.retryable = report.reason, report.retryable
				if told != nil {
					c.kept.failure = strings.TrimPrefix(told.Error(), agentlaunch.Failed)
				}
			}
			r.mu.Unlock()
			finish(outcomeAs(stopped, err))
			// A standing goal is judged on the reply when a turn ended well, and the agent continues when the goal is not done. A turn
			// from a run nobody types into is never judged, because it worked on the run's message rather than on the goal. The judging
			// uses the turn's context, which the session's Stop cancels, so a gate or the judge's call ends with it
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
		if known {
			// A stop that came once the turn had ended well, such as while its goal was judged, stopped what followed it and is told as a stop
			stopped = stopped || err == nil && report.card == nil && ctx.Err() != nil
		} else {
			// A turn that could not begin is told from the refusal it ended with. Its report reads the provider and credential registries, so
			// it is worked out before the run's lock
			stopped = ctx.Err() != nil
			report = a.reported(r, err, stopped, exit, before)
		}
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
		// A reply stopped from outside is reported to the agent_loop_stopped hooks once the session is released, with the reason and the
		// turn the stop ended
		cause, severed := r.halt, r.severed
		if !known {
			told, signIn = a.toldOf(r, err, stopped, exit, report)
		}
		switch {
		case stopped:
			a.notify(r, agentlaunch.Stopped)
		case err != nil:
			a.notify(r, told.Error())
			failed = true
			if signIn != nil {
				r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_SignIn{SignIn: signIn}})
			}
			if report.card != nil {
				r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Failure{Failure: report.card}})
			}
		case report.card != nil:
			// A turn that its own exit failed, with no error to tell, is told by the card of that exit
			failed = true
			r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Failure{Failure: report.card}})
		}
		if was := r.failed; was != failed {
			r.failed = failed
			if r.stir != nil {
				r.stir()
			}
		}
		// Whatever watches the session hears the turn's id, the row of the user message that started it and why it ended, which a host that
		// addresses the turn by its row reads. Row 0 for a turn that stored no user message, so such a host refuses to address it
		if turn != "" {
			r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Turn{Turn: &agentv1.TurnBoundary{TurnId: turn, UserRow: row, Exit: exit}}})
		}
		// The turn's end was told, so the session shows what comes next
		r.muted = false
		if text.ticket != nil {
			end := turnEnd{reply: r.final, err: cmp.Or(told, err), stopped: stopped, halted: cause, exhausted: r.usedUp,
				answered: r.spent.calls - r.turnCalls, turn: turn, row: row, exit: exit, models: r.explainers()}
			if r.usedUp {
				end.budget = r.steps
			}
			if !stopped {
				end.reason, end.retryable = report.reason, report.retryable
			}
			if failure, ok := errors.AsType[*provider.APIError](err); ok {
				end.cause, end.provider = string(failure.Kind), failure.Provider
				if reset := resetOf(failure); reset > 0 {
					end.resets = time.Now().Add(reset)
				}
			}
			text.ticket.end(end)
		}
		// The guidance that the agent had not read when the reply ended, however it ended, becomes the next message in its place among
		// the user's messages, so nothing the user typed waits for a step that no reply takes. It is queued before an exhausted account
		// holds the queue, so the hold covers it too
		ran = true
		if r.child == nil {
			a.unsteered(r)
		}
		r.mu.Unlock()
		// A turn that failed on the session's account reports once that the account ran out, and what the user can do. Queued messages are
		// held until the account can be used again, so they do not fail on it in turn. A turn on a model that a run named used a different
		// account, so its failure is not reported here
		if failed && (text.wants == nil || !text.wants.routed) {
			a.exhaustedAccount(r)
		}
		if stopped {
			a.loopStopped(r, severed, cause)
		}
		stop()
	}
}

// What the end of a turn tells besides its reply: the card a client draws for its failure, nil for a turn that did not fail, why it failed
// or ended short in the words of the failure reasons, and whether sending its message again may work
type endReport struct {
	card      *agentv1.Failure
	reason    string
	retryable bool
}

// reported works out what the end of the turn tells, r.mu not held: from the exit the turn named, or from the error it failed with on the
// route it failed on, the main provider named on the card of a fallback whose sign-in failed after the main one's did. Nothing for a turn
// something stopped. before is the request the session sent last before the turn began
func (a *Agent) reported(r *run, err error, stopped bool, exit string, before *sentRequest) endReport {
	var out endReport
	verdict, named := agentfailure.ExitOf(exit)
	if stopped || err == nil && !named {
		return out
	}
	settings := a.settings(r)
	r.mu.Lock()
	sent := r.sent
	var signIn *signInFailure
	var active provider.Route
	if f := r.failover; f != nil && f.active.Model != "" {
		signIn, active = f.signIn, f.active
	}
	r.mu.Unlock()
	route := a.failedRoute(r, settings, err, sent, before)
	instance, _ := a.providers.Instance(settings, route.Provider)
	switch {
	case err != nil:
		var credential credentials.Credential
		if instance.ID != "" {
			credential, _ = a.credentials.Credential(a.credentials.Carried(instance, route))
		}
		surface, ok := agentfailure.Of(err, route, instance, credential)
		if ok && signIn != nil && routeKey(route) == routeKey(active) && route.Account == active.Account {
			if main, found := a.providers.Instance(settings, signIn.provider); found {
				surface = surface.Primary(main)
			}
		}
		if ok {
			out.card = surface.Proto()
		}
		failure, refused := errors.AsType[*provider.APIError](err)
		stands, standing := agentfailure.Verdict(exit)
		switch {
		case standing:
			out.reason, out.retryable = stands.Code, stands.Retryable
		case refused:
			out.reason, out.retryable = string(agentfailure.ReasonOf(failure)), failure.Retryable()
		case ok:
			out.reason, out.retryable = surface.Code, surface.Retryable
		}
	case named:
		out.reason, out.retryable = verdict.Code, verdict.Retryable
		if verdict.Fails {
			out.card = verdict.Surface(route, instance).Proto()
		}
	}
	return out
}

// toldOf returns the error the end of a turn tells its windows and whatever waited for it, with the mark of a failed turn and possible
// secrets masked, because a provider's message may quote a key or a signed address, and what a client needs to offer the sign-in that leads
// it. A turn that its own exit failed with no error to tell is told in the words of that exit. nil for a turn that was stopped or did not
// fail. r.mu held
func (a *Agent) toldOf(r *run, err error, stopped bool, exit string, report endReport) (error, *agentv1.SignIn) {
	switch {
	case stopped:
	case err != nil:
		words, signIn := a.ledFailure(r, err)
		return errors.New(agentlaunch.Failed + words), signIn
	case report.card != nil:
		return errors.New(agentlaunch.Failed + agentfailure.Told(exit, report.card.GetCode(), report.card.GetProviderTitle(),
			cmp.Or(r.asked, r.model))), nil
	}
	return nil, nil
}

// explainers returns the models an explanation of the turn's end may name: the model its last request went to, the model it asked for and
// the session's own. r.mu held
func (r *run) explainers() []string {
	models := []string{r.asked, r.model}
	if r.sent != nil {
		models = append(models, r.sent.route.Model)
	}
	return models
}

// failedRoute returns the route the turn failed on: the one its last request went to when it sent one, otherwise the one the session's
// next request takes, or the main route as far as it is known when that can't be had
func (a *Agent) failedRoute(r *run, settings *config.Config, err error, sent, before *sentRequest) provider.Route {
	if sent != nil && sent != before {
		return sent.route
	}
	if _, route, routeErr := a.currentBy(r, a.viewing(r)); routeErr == nil {
		return route
	}
	return a.unrouted(r, settings, err)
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
		// A session another process runs shows the route recorded by that process, with nothing worked out from the settings here: the
		// provider and its account by their titles, the model, the effort and the speed its requests ask for, and why it runs there
		route = provider.Route{Provider: session.GetProvider(), Model: session.GetModel(), Account: session.GetAccount()}
		model, effort, speed, routeFrom = route.Model, session.GetEffort(), session.GetSpeed(), session.GetRouteFrom()
		if instance, ok := a.providers.Instance(settings, route.Provider); ok && route.Account != "" {
			account = accountTitle(instance, route.Account)
		}
	} else {
		// The state shows the route's provider and model, which no provider account changes, so the account is read from storage without
		// renewing anything for it
		route, effort = a.ownBy(r, a.viewing(r))
		// The model is shown in the form its settings write it, and the account by its title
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
	used, window, estimated, compressions, source := a.dialOf(r, read)
	// The context engine counts this run's compressions and the store counts every compression in the conversation, so the count never
	// starts over when the session runs again, here or in another process
	if store != nil {
		if kept, err := store.Counters(a.ctx, r.sessionID()); err == nil {
			compressions = max(compressions, kept.Compressions)
		}
	}
	// Whether a setting pins the window shown or it stands in for one no source gives, from what this computer keeps
	marker := a.windowMarker(a.ctx, settings, route, window)
	title := a.providerTitle(settings, route.Provider)
	goal := shownGoal(session)
	mixture := a.mixtureOf(r)
	folder, project := a.locatedIn(session)
	_, from := a.effortOf(r, false)
	images := a.takesImages(r, settings, route)
	modelFrom, nextModel := a.modelReach(r)
	hit := cacheHit(session)
	// The prompt cache is read before the run's lock, which naming the session's route takes
	cache := a.promptCacheState(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	latency, rate := r.spent.pace()
	// The session's listing shows this provider and model while the record has neither, such as before the first model call
	r.routed = routedAs{provider: title, model: route.Model}
	requested, served := r.modelsAsked()
	// Each window adds whether the session runs on the window's profile, and whether that window may write it, when it reads the state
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
		ContextMarker:    marker,
		ContextEstimated: estimated,
		ContextSource:    source,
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
		ReplyOutput:      max(r.spent.Output-r.turnOutput, 0),
		PromptCache:      cache,
		RequestedModel:   unlessShown(requested, route.Model, model),
		ServedModel:      unlessShown(served, route.Model, model),
	}}}
}

// modelsAsked returns the model the session's last call asked for and the model the provider says served it, r.mu held. A fallback that
// served the call under its own model, with no deployment named by a response header, is told as the main model it stands in for and the
// fallback that served it
func (r *run) modelsAsked() (string, string) {
	requested, served := r.asked, r.served
	if f := r.failover; f != nil && f.active.Model != "" && f.primary.Model != "" && f.primary.Model != f.active.Model &&
		requested == f.active.Model && (served == "" || served == requested) {
		return f.primary.Model, f.active.Model
	}
	return requested, served
}

// unlessShown returns the model, empty when it is one of the models the state shows already
func unlessShown(model string, shown ...string) string {
	if slices.Contains(shown, model) {
		return ""
	}
	return model
}

// Whether another live process runs the session and records its route, which a view here shows unchanged
func recordedElsewhere(session *sessionsv1.Session) bool {
	owner := session.GetOwner()
	return owner != nil && !owner.GetHere() && (session.GetProvider() != "" || session.GetModel() != "")
}

// Why the session's own route runs where it does, following how ownBy picks that route. While a run, a mixture or the voice mode model
// has the turn, this is the fallback the session used before, if any. Otherwise it is why the next call runs off the session's own
// settings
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
		// Opened from what this computer keeps, so the state asks no server. A turn's next step binds the engine again with its own context
		a.engine(r, a.contextEnv(models.Offline(a.ctx), r, settings, instance, route, a.helpers(r, settings, route)))
	}
}

// routedAs is the provider, by its title, and the model that a session's state last showed.
type routedAs struct {
	provider, model string
}

// Dollars the recorded session's model calls cost so far by the store's count, the provider's figure preferred over the estimate. 0 when
// the cost is not known or there is no record
func costOf(session *sessionsv1.Session) float64 {
	if actual := session.GetUsage().GetActualCost(); actual > 0 {
		return actual
	}
	return session.GetUsage().GetEstimatedCost()
}

// How full the session's context is, for the dial in its status line: the size, the window, whether the size is estimated, and the
// compressions so far. Zeros while nothing is known
func (a *Agent) dial(r *run) (int, int, bool, int) {
	used, window, estimated, compressions, _ := a.dialOf(r, nil)
	return used, window, estimated, compressions
}

// The session's dial, and where its size comes from as contextSource names it. Session is the record as just read, nil when it was not
// read. The record shows whether it keeps a provider count to measure the context from. The transcript mark is read first. When the
// transcript has not moved since the kept size was worked out, its messages are unchanged, so the size and its source are given again
// without reading them
func (a *Agent) dialOf(r *run, session *sessionsv1.Session) (int, int, bool, int, string) {
	if a.contexts == nil {
		return 0, 0, false, 0, sourceLocal
	}
	engine := a.contexts.Engine(r.sessionID())
	if engine == nil {
		return 0, 0, false, 0, sourceLocal
	}
	status := engine.Status()
	store, err := a.store()
	if err != nil || status.Window <= 0 {
		return 0, 0, false, status.Compressions, sourceLocal
	}
	id := r.sessionID()
	// A record read without a kept count gives nothing to restore, so the store is not asked for the count again
	restoring := session == nil || keepsAnchor(session)
	at := markOf(a.ctx, store, id)
	if used, estimated, ok := r.unmoved(at, restoring); ok {
		r.mu.Lock()
		source := r.sizedSource
		r.mu.Unlock()
		return min(used, status.Window), status.Window, estimated, status.Compressions, cmp.Or(source, sourceLocal)
	}
	history, err := store.Messages(a.ctx, id, sessions.Model)
	if err != nil || len(history) == 0 {
		return 0, status.Window, false, status.Compressions, sourceLocal
	}
	if restoring {
		a.restoreAnchor(a.ctx, r, history)
	}
	used, estimated := r.measured(history, at)
	source := contextSource(r.pricing().anchor, history)
	r.mu.Lock()
	r.sizedSource = source
	r.mu.Unlock()
	return min(used, status.Window), status.Window, estimated, status.Compressions, source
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
	// The effort is the subagent's own effort, otherwise the effort a run asks for the turn, then the session's own effort, the effort
	// set for the call's model, and finally the profile effort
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

// The effort the session is set to, ignoring what a run asks for the running turn: the subagent's own effort, otherwise the session's own
// setting, then the effort set for its model by name, then the profile effort
func (a *Agent) ownEffort(r *run) string {
	effort, _ := a.effortOf(r, false)
	return effort
}

// Stores the message at the end of the session and shows it to the windows, after every transcript change asked for before it
func (a *Agent) append(store sessions.Store, r *run, message *sessionsv1.Message) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	r.charged(message)
	landed, muted := r.landed, r.muted
	r.mu.Unlock()
	// A row the muted turn adds is kept for the model and hidden from the transcript
	if muted {
		hideMuted(message)
	}
	if landed != nil && message.GetRole() == sessionsv1.Role_ROLE_USER {
		if adopted, err := a.adopt(store, r, landed, message); adopted || err != nil {
			return err
		}
	}
	if err := a.persist(store, r, message); err != nil {
		if err := a.divert(r, err, message); err != nil {
			return err
		}
	}
	a.shedCheckpoints(store, r, message)
	cfg := a.settings(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.shown = max(r.shown, message.GetId())
	r.publish(messageEvent(a.showMessage(cfg, message)))
	return nil
}

// land stores the background result the message tells in the run's session once, as work takes the message up and before its turn takes
// the conversation, since the store refuses a detached row while any turn of the session runs (upstream detached_results.py). The row is
// keyed by sessions.DeliveryKey over the compression lineage, so a result that a turn stored before its process ended, or before the ledger
// heard of it, is found again and never stored twice. A row stored now is shown to the windows at once, and the turn then takes it as its
// own message (adopt). A row found again that is the newest of the session was never answered, and the turn answers it the same way. It
// reports whether the turn runs: a result the session has and answered is recorded as received, and one the store refused waits in the
// queue again (holdBack), where it is never lost
func (a *Agent) land(ctx context.Context, r *run, q queued) bool {
	store, err := a.store()
	if err != nil {
		a.holdBack(r, q)
		return false
	}
	key, err := sessions.DeliveryKey(q.owed, "")
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("A background result without its delegation id was held back")
		a.holdBack(r, q)
		return false
	}
	id := r.sessionID()
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: cmp.Or(q.display, q.text), DataUse: q.dataUse}
	r.writing.Lock()
	row, stored, err := store.AppendOnce(ctx, id, key, message)
	if err == nil && stored {
		cfg := a.settings(r)
		r.mu.Lock()
		r.landed = message
		r.shown = max(r.shown, message.GetId())
		r.publish(messageEvent(a.showMessage(cfg, message)))
		r.mu.Unlock()
	}
	r.writing.Unlock()
	switch {
	case err != nil:
		log.Info().Str("session", id).Str("delegation", q.owed).Err(err).Msg("A background result could not land in its session, so it waits in the queue")
		a.holdBack(r, q)
		return false
	case stored:
		return true
	}
	// The result reached the conversation before. It still opens a turn when nothing came after it, and is recorded as received otherwise
	found, err := a.unanswered(ctx, store, id, row)
	if err != nil {
		log.Info().Str("session", id).Str("delegation", q.owed).Err(err).Msg("A background result could not be looked up, so it waits in the queue")
		a.holdBack(r, q)
		return false
	}
	if found == nil {
		a.async.told(q.owed)
		return false
	}
	r.mu.Lock()
	r.landed = found
	r.shown = max(r.shown, found.GetId())
	r.mu.Unlock()
	return true
}

// unanswered returns the stored message of the row when it is the newest active row of the session, which nothing answered yet, and nil
// when the row is in an earlier segment of the conversation or a later row follows it
func (a *Agent) unanswered(ctx context.Context, store sessions.Store, id string, row int64) (*sessionsv1.Message, error) {
	newest, err := store.Watermark(ctx, id)
	if err != nil || newest != row {
		return nil, err
	}
	messages, err := store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return nil, err
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetId() == row {
			return messages[i], nil
		}
	}
	return nil, nil
}

// adopt takes the background result row that land stored or found as the turn's own message, so the result is stored once: the message
// takes the row's id, uid, time and version, and the notes the turn sends with it become the text the model receives for the row. The
// prompt a refusing hook keeps in its place is stored instead, with the row marked rewound, so the model never reads a result its turn
// refused. It reports whether the message took the row; another user message of the run leaves the row for the turn's own message
func (a *Agent) adopt(store sessions.Store, r *run, landed, message *sessionsv1.Message) (bool, error) {
	id := r.sessionID()
	if message.GetText() == withheldPrompt {
		r.mu.Lock()
		r.landed = nil
		r.mu.Unlock()
		if _, err := store.Deactivate(a.ctx, id, landed.GetId()); err != nil {
			return false, err
		}
		return false, nil
	}
	if strings.ToValidUTF8(message.GetText(), "�") != landed.GetText() {
		return false, nil
	}
	if sent := message.GetSent(); sent != "" && sent != landed.GetSent() {
		// While the run writes through a receipt stream, the text the model receives for the row is a write of that stream
		var err error
		if stream := r.writesThrough(); stream != nil {
			_, _, err = receipted(a.ctx, store, stream, func() (int, error) {
				return workers.SetMessageAPIContent(a.ctx, stream, landed.GetId(), landed.GetText(), sent)
			})
		} else {
			_, err = store.SetSent(a.ctx, id, landed.GetId(), landed.GetText(), sent)
		}
		if err != nil {
			return false, err
		}
	}
	message.Id, message.Uid, message.Time, message.Version, message.Once = landed.GetId(), landed.GetUid(), landed.GetTime(), landed.GetVersion(),
		landed.GetOnce()
	r.mu.Lock()
	r.landed = nil
	r.text.Reset()
	r.reasoning.Reset()
	r.shown = max(r.shown, message.GetId())
	r.mu.Unlock()
	return true, nil
}

// Sheds the checkpoints of the provider's own compaction that the older replies of the session keep, once the reply stored keeps a newer
// one: only the newest is replayed, and each is large. A reply that was not stored has no id and sheds nothing. A failure leaves the rows
// as they were and is logged (upstream _prune_shadowed_checkpoints, run by every insert)
func (a *Agent) shedCheckpoints(store sessions.Store, r *run, message *sessionsv1.Message) {
	if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetId() <= 0 {
		return
	}
	for key, carrier := range message.GetCarriers() {
		shedder := a.transports.Shedder(key, carrier)
		if shedder == nil {
			continue
		}
		shed := func(old []byte) ([]byte, bool) { return shedder.Shed(key, carrier, old) }
		if _, err := store.ShedCarriers(a.ctx, r.sessionID(), message.GetId(), key, shed); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Older checkpoints of the provider's compaction could not be dropped")
		}
	}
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
	// A muted turn's work reaches nobody watching the session (muted.go)
	if r.muted && mutes(event) {
		return
	}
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
	// The listing of the sessions this process runs changed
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
	// A muted turn's own notice is neither shown nor kept, since a kept one shows to every window that opens the session later
	if r.muted && mutes(noticeEvent(text)) {
		return
	}
	after, id := r.shown, r.sessionID()
	r.notices = append(r.notices, notice{after: after, text: text})
	if !r.reading && id != "" {
		a.writeIn(&r.noting, func(ctx context.Context, store sessions.Store) {
			if err := store.Note(ctx, id, after, text); err != nil {
				log.Debug().Str("session", id).Err(err).Msg("A session's notice could not be stored")
			}
		})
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

// Moves the notices given after the kept message to right after it, for a session cut back to the message with the given id and the
// messages before it, r.mu held
func (r *run) forget(kept int64) {
	for i := range r.notices {
		r.notices[i].after = min(r.notices[i].after, kept)
	}
	r.shown = min(r.shown, kept)
}

// showMessage returns message as a window, a chat app and the API are shown it: the notes the model wrote between steps apart from its
// reasoning as the profile's setting says, and hidden tool call arguments redacted.
func (a *Agent) showMessage(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if message == nil {
		return message
	}
	message = sessionsserver.Projection(cfg, a.sessions)(message)
	if a.tools == nil {
		return message
	}
	return a.tools.Show(cfg, message)
}

func messageEvent(message *sessionsv1.Message) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: message}}
}

func deltaEvent(text, reasoning string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: text, Reasoning: reasoning}}}
}

// Event listing the approval prompts that wait, with an empty list when nothing waits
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

// Adds a message the session gets from outside a turn, such as a message a background process sends when it ends. The user sees its
// title, and the agent answers it in a separate turn after the running one
func (a *Agent) deliver(r *run, notice tools.Notice) error {
	if !a.holds(r) {
		if noted, err := a.noteClosed(r, notice); noted || err != nil {
			return err
		}
	}
	// The settings take r.mu themselves, so they are read before the lock
	settings := a.settings(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	// The title of a warning whose turn the session's surface hides is hidden with it. News that arrives while a muted turn runs is no part
	// of that turn, so its title shows
	if notice.Title != "" && !(notice.Diagnostic && a.quiet(settings, r.known)) {
		a.notifyLive(r, notice.Title)
	}
	if notice.Text == "" {
		return nil
	}
	r.pushNotice(queued{text: notice.Text, notice: true, started: approvals.StartedProcess, title: notice.Title, kind: notice.Kind,
		key: notice.Key, diagnostic: notice.Diagnostic, resumes: notice.Resumes, wakes: notice.Wakes, beat: notice.Beat,
		dataUse: notice.DataUse})
	return a.kick(r)
}

// noteClosed writes a notice for a session whose chat ended, such as one the user closed with /new, /clear or an exit, into its
// transcript as a note that its next turn reads, since no turn of the ended chat takes the notice up (upstream session_completion_notes).
// The model reads the note and the user sees its title at its place. The note is keyed by sessions.CompletionKey with an id minted for
// the notice, so a write the store tries again stores it once. It reports false, with nothing written, for a session that did not end or
// that a summary continued, whose next run takes the notice up as a turn, and for a session another live process runs, which keeps the
// notice for this process's next run of it
func (a *Agent) noteClosed(r *run, notice tools.Notice) (bool, error) {
	if notice.Text == "" {
		return false, nil
	}
	store, err := a.store()
	if err != nil {
		return false, nil
	}
	id := r.sessionID()
	session, err := store.Get(a.ctx, id)
	if err != nil || session.GetEnded() == nil || session.GetEndReason() == sessions.EndCompression {
		return false, nil
	}
	key, err := sessions.CompletionKey(strs.Random(16))
	if err != nil {
		return false, err
	}
	note := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: notice.Text, Display: "hidden", DataUse: notice.DataUse}
	if notice.Diagnostic {
		note.Category = diagnosticRow
	}
	row, _, err := store.AppendOnce(a.ctx, id, key, note)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("A notice for an ended session could not be kept as a note, so it waits for the session's next run")
		return false, nil
	}
	// The title of a warning the session's surface hides is hidden with its note
	if notice.Title != "" && !(notice.Diagnostic && a.quiet(a.settings(r), session)) {
		if err := store.Note(a.ctx, id, row, notice.Title); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("The title of a note kept for an ended session could not be stored")
		}
	}
	return true, nil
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
	// A result that arrives while a muted turn runs is no part of that turn, so its title shows
	switch {
	case c.late && c.explain:
		a.notifyLive(r, c.title+" "+lateResult)
	case c.announce:
		a.notifyLive(r, c.title)
	}
	r.pushNotice(queued{text: c.message, notice: true, owed: c.id, title: c.title, late: c.late, started: approvals.StartedDelegation,
		kind: noticeDelegation, resumes: c.resumes, wakes: c.wakes, dataUse: c.dataUse})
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
