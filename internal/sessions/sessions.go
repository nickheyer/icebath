package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var ErrNotFound = connect.NewError(connect.CodeNotFound, "There is no such session. Your sessions are in /sessions.")

// Who set a title, least authority first: a title is only replaced by one of the same authority or more, a user's always
const (
	TitleDerived = "derived"
	TitleLLM     = "llm"
	TitleUser    = "user"
)

// Why a conversation ended at a session. Nothing else ends a session: whether one runs now is told by its owner
const (
	// The user started a new session in its window
	EndNewSession = "new_session"
	// It went on in a child session holding its summary
	EndCompression = "compression"
	// A chat app's chat was reset, moved to another session, or started over after sitting idle, at a new day, or once suspended
	EndReset     = "session_reset"
	EndSwitch    = "session_switch"
	EndIdle      = "idle"
	EndDaily     = "daily"
	EndSuspended = "suspended"
	// A session of a chat app waited to go on after a restart longer than it may
	EndResumeExpired = "resume_pending_expired"
	// It was imported from another agent, ended as it came
	EndImported = "imported"
)

// How a session came from its parent
const (
	// It goes on where compression ended its parent
	RelationContinuation = "continuation"
	// A user cloned its parent
	RelationBranch = "branch"
	// Its parent's agent started it for a task
	RelationSubagent = "subagent"
	// It started from a copy of its parent's messages, such as a memory review
	RelationFork = "fork"
	// Its parent started it without copying its messages, such as a background task
	RelationSpawned = "spawned"
)

// Relations a session may have, in the order a user reads them
var Relations = []string{RelationContinuation, RelationBranch, RelationSubagent, RelationFork, RelationSpawned}

// Source of every session of a subagent's conversation, its continuations included
const SourceSubagent = "subagent"

// Surface that has the session now, such as tui, acp or a chat app's name, the one that made it when none took it up since
func Surface(session *sessionsv1.Session) string {
	if surface := strings.TrimSpace(session.GetSurface()); surface != "" {
		return strings.ToLower(surface)
	}
	return strings.ToLower(strings.TrimSpace(session.GetSource()))
}

// Whether a session that ended for the reason was left on purpose, its conversation over: a new session or a reset chat
func Boundary(reason string) bool {
	switch reason {
	case EndNewSession, EndReset, EndSwitch, EndIdle, EndDaily, EndSuspended, EndResumeExpired:
		return true
	}
	return false
}

// Title of the hidden session a bot answers its messages in, whose name is its identity: it is never renamed and keeps its title from others
const BotChat = "Bot Session"

// Messages of a session a read returns
type View int

const (
	// What the model is sent: the active messages
	Model View = iota
	// What the user sees: the active messages and those compaction folded away
	Display
	// Every message, rewound ones too
	All
)

// Change of a session's record. nil fields are left as they are
type Change struct {
	// Model and provider a turn runs on, and their address as the settings it was read from write it, every ${NAME} kept
	Model, Provider, BaseURL *string
	// Working directory and its git facts
	Directory, GitBranch, GitRoot *string
	// What the session is doing now, which also moves its last activity. Empty clears it
	Activity *string
	Yolo     *bool
	// Keys merged into the model settings of the session, a nil value removing its key
	ModelConfig map[string]any
	Peer        *sessionsv1.Peer
	// Surface that has the session now. The surface that made it never changes
	Surface *string
	// Account of its provider the session is on
	Account *string
	// Effort and speed the requests of the session's last step asked for, empty speed for the usual one
	Effort, Speed *string
	// Why the session's last step ran on another route than its own settings give: fallback, mixture or voice. Empty for its own
	RouteFrom *string
}

// Messages around one of a session's messages
type Window struct {
	Messages      []*sessionsv1.Message
	Before, After int
	// Messages of the session before and after the window, nearest last and first, when asked for
	Start, End []*sessionsv1.Message
}

// Process that runs a session now
type Owner struct {
	Process string
	Since   time.Time
}

// Refusal of a write to a session another live process runs
type Elsewhere struct {
	Session string
	Owner   running.Process
}

func (e *Elsewhere) Error() string {
	if e.Owner.Purpose == running.AsServer {
		return "The server runs this session. Clone it to continue here."
	}
	if e.Owner.Started.IsZero() {
		return "This session belongs to another process and is read-only here. Clone it to continue here."
	}
	return "This session is running in another terminal. Clone it to continue here."
}

// The refusal as a service answers it
func (e *Elsewhere) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}

// Note is a line that a session showed its windows outside its messages, such as a refusal or a command's answer. After is the last
// message id shown before it, 0 when it came before every message.
type Note struct {
	After int64
	Text  string
}

// Refusal of a transcript write to a session this process does not run
var ErrNotOwned = errors.New("This session is not running here, so nothing was saved to it.")

// Refusal to run a session in a process that could not record itself among the processes of the settings folder
var ErrNoProcess = errors.New("This terminal could not record itself in the settings folder, so it can't run sessions. Check that the " +
	"settings folder is writable, then start icebath again.")

// Refusal of a compaction whose session changed in place since its messages were read. A new summary of the messages now there is made
var ErrStale = errors.New("The session changed while it was being summarized.")

// Store of sessions and their messages, shared by every process that opens it
type Store interface {
	Records
	Transcripts
	Prompts
	Upkeep
	Ownership
	Admissions
	Compression
	Gateway
	Tallies
	Delegations
	// Tells the channel the ids of sessions as they are made, changed or deleted, by this process or another, none for when anything may
	// have changed, until stop
	Subscribe() (changes <-chan []string, stop func())
	// Name of the database open now, which no other database the store opens while the process runs shares, nor the same file opened
	// again. The name changes as the store lets go of a file and as it opens one
	Database() string
	// Lets go of the files it holds open and of what it found of them, opening the files then there on its next use, as a restore of a
	// backup writes over them
	LetGo() error
}

// Delegations keeps the records of finished background delegations with the session that started them, so they stay listed and reachable
// for as long as that session exists, and go when it is deleted. A record is the agent's own JSON, read only when someone asks for it.
type Delegations interface {
	// KeepDelegation stores the finished delegation's record, replacing one stored under its id. It returns ErrNotFound when the session
	// that started the delegation was deleted.
	KeepDelegation(ctx context.Context, kept KeptDelegation) error
	// KeptDelegations returns the records stored for the conversations that the sessions with the given ids are in, oldest first, so a
	// record is found from every session that continued the session that started it. It returns only the records of the extension or other
	// starter named by By when it is set, and only those with a failed task when Failed is set.
	KeptDelegations(ctx context.Context, filter DelegationFilter) ([][]byte, error)
}

// KeptDelegation is a finished background delegation in the store's form: its id, the session that started it, the extension or other
// starter that started it when the agent did not, its end time, whether one of its tasks failed, and its record.
type KeptDelegation struct {
	ID, Session, By string
	Completed       time.Time
	Failed          bool
	Record          []byte
}

// DelegationFilter selects kept delegation records by conversation: the conversations that the sessions with the ids are in. By narrows
// them to one starter's records, and Failed to the records with a failed task.
type DelegationFilter struct {
	Sessions []string
	By       string
	Failed   bool
}

// Who runs each session: one live process at a time, which alone writes its transcript
type Ownership interface {
	// Takes the session for this process. Refused with *Elsewhere while another live process has it. A dead owner's session is taken
	// over, and its admissions move to this process in the same transaction
	Own(ctx context.Context, id string) error
	// Lets the session go
	Disown(ctx context.Context, id string) error
	// Sessions of the profile, of every profile for none, that a live process runs
	Owned(ctx context.Context, profile string) ([]*sessionsv1.Session, error)
	// OwnedElsewhere counts sessions that other live processes run, without subagents when top is set.
	// A profile narrows the count to that profile.
	OwnedElsewhere(ctx context.Context, profile string, top bool) (int, error)
}

// What model calls ran on: the model, and the provider and address that billed them as the settings write them, every ${NAME} kept; an
// empty provider is the session's own
type Billing struct {
	Model, Provider, BaseURL string
}

// Session records. A write to a session another live process runs is refused with *Elsewhere
type Records interface {
	// Makes a session holding the messages given. A session with a parent names its relation
	Create(ctx context.Context, session *sessionsv1.Session, messages ...*sessionsv1.Message) (*sessionsv1.Session, error)
	Get(ctx context.Context, id string) (*sessionsv1.Session, error)
	// Sessions returns the session records for the given ids, whichever process runs each session, each with the first message the user
	// sent as its preview. An id with no session is left out.
	Sessions(ctx context.Context, ids []string) ([]*sessionsv1.Session, error)
	// Session of the profile an id, the unique start of one among the profile's, or a title names, a title followed to its newest numbered
	// continuation. An empty profile takes a session of any profile, and of a title the newest of any that holds it
	Resolve(ctx context.Context, profile, ref string) (*sessionsv1.Session, error)
	// Session of the profile a title alone names, followed to its newest numbered continuation. Any profile's when none is given
	Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error)
	// Sessions the filter matches, and whether more do than its limit let through
	List(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Lists as List does, none read for its preview
	Bare(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Sessions the filter matches as List finds them, in its order, whose model settings hold the key with a value other than null, none
	// carrying its preview. The filter's limit and offset are left out, so every one of them is listed
	Holding(ctx context.Context, filter *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error)
	// Subagents of the sessions of the ids, as the filter lets them through, each the first session of its conversation, none carrying its
	// preview. The filter's limit and offset are left out
	Subagents(ctx context.Context, filter *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error)
	// Sets the title at the authority of its source, returning the title stored: empty when one of more authority holds the session
	SetTitle(ctx context.Context, id, title, source string) (string, error)
	// Title after the base not yet taken among the profile's sessions: the base itself, otherwise the base numbered one past its highest
	NextTitle(ctx context.Context, profile, base string) (string, error)
	// Deletes the session's conversation and the conversations of its subagents, returning every session deleted
	Delete(ctx context.Context, id string) ([]string, error)
	Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error)
	Update(ctx context.Context, id string, change Change) error
	// Merges values into the session's own settings key by key, a nil value dropping its key, and bare when given: into the values chosen
	// for the session, or with fixed into the base it took from its profile, marked fixed. The settings as stored after
	Configure(ctx context.Context, id string, values map[string]any, bare *bool, fixed bool) (*Overrides, error)
	// Sets the key of the model settings of the session this process runs to the value, a nil value dropping it, only while the text field
	// of what the key holds still reads as expected, empty for a key or field not set. Whether it was set
	Swap(ctx context.Context, id, key, field, expected string, value any) (bool, error)
	// Runs the session on another profile from now on, with its whole conversation and its subagents' conversations. A title the profile
	// holds already is numbered again
	Move(ctx context.Context, id, profile string) error
	// Deletes every session run on the profile, and what the gateway keeps of its chats
	Clear(ctx context.Context, profile string) error
	// Moves every session of a renamed profile, the keys of its chats and its routes to its new name
	Rekey(ctx context.Context, old, renamed string) error
	// Ends the conversation at the session for a boundary reason, keeping the first reason it was ended for
	End(ctx context.Context, id, reason string) error
	// Takes back the boundary a person left the conversation at, as they go back to it. A compression is never taken back
	Reopen(ctx context.Context, id string) error
	// Clones the session: its committed messages copied into a new session whoever runs it
	Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error)
	// Counts what calls of the session took, by what they ran on and the helper task they ran for, empty for its own turns. A usage whose
	// cost status is unknown counts its calls as not priced, one that is included as covered by a subscription
	RecordUsage(ctx context.Context, id string, billed Billing, task string, usage *sessionsv1.Usage) error
}

// Messages of sessions
type Transcripts interface {
	Messages(ctx context.Context, id string, view View) ([]*sessionsv1.Message, error)
	// Tool calls and their results of the session after the message id given, oldest first, rewound and folded ones too: each message of the
	// assistant that calls tools, with its calls, and each tool result, with its text, every one carrying only its id, role, time and the id
	// of the call it answers besides
	ToolTraffic(ctx context.Context, id string, after int64) ([]*sessionsv1.Message, error)
	// Stores the messages at the end of the session this process runs, giving each its id, time and uid
	Append(ctx context.Context, id string, messages ...*sessionsv1.Message) error
	// Takes back the user's message and everything after it in the session this process runs, returning how many messages went
	Rewind(ctx context.Context, id string, message int64) (int, error)
	// Note stores a notice that the session this process runs showed its windows outside its messages, placed after the message with the
	// given id, or before every message for 0, so a window that opens the session later shows it in the same place.
	Note(ctx context.Context, id string, after int64, text string) error
	// Notes returns the notices stored for the session, oldest first.
	Notes(ctx context.Context, id string) ([]Note, error)
	// Replaces what is kept of the messages a user sent the session under the id a chat app knows them by, and of every copy of them a
	// branch or a compaction made: their text becomes the text given and what they carried is dropped. Reworded names lines that other
	// messages of the user's quote, such as what a chat of several people was shown of a message, each with what takes its place.
	// It gives the messages that changed as they now stand in the session, none when it holds nothing of the kind
	Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error)
	Around(ctx context.Context, id string, message int64, window, bookend int, roles []sessionsv1.Role) (Window, error)
	// Messages the user sent, newest first
	Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error)
	Search(ctx context.Context, search *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error)
	// Rebuild of the search index under way, nil when it is complete: searches meanwhile scan the messages it has yet to reach
	Indexing(ctx context.Context) (*sessionsv1.Indexing, error)
	// Session a message belongs to, and the message, rewound or folded away by compaction as well. ErrNotFound when there is none
	Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error)
	Export(ctx context.Context, export *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error)
	// Stores the transcripts, each of the profile given when it names none
	Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error)
	// How many messages Messages reads of the session for Display, 0 for no session of the id
	Shown(ctx context.Context, id string) (int, error)
	// How many messages the session stores, rewound and folded ones too, the highest id among them, 0 for none, and a count that every edit
	// in place of one of them moves. Of one database the three stay the same only while the messages do: a message stored takes an id past
	// every id the database gave before, one taken out lowers the count, and an edit moves the third. ErrNotFound for no session of the id
	TranscriptMark(ctx context.Context, id string) (count, last, revision int64, err error)
	// Highest id of the messages each session of the ids stores, rewound and folded ones too. A session that stores none, or an id of no
	// session, is not in the map
	Heads(ctx context.Context, ids []string) (map[string]int64, error)
}

// How many messages of the session a user sees, as Messages reads them for Display
func ShownCount(ctx context.Context, store Store, id string) (int, error) {
	return store.Shown(ctx, id)
}

// System prompts sessions keep, so a provider's prompt cache holds them from run to run
type Prompts interface {
	SystemPrompt(ctx context.Context, id string) (string, error)
	SetSystemPrompt(ctx context.Context, id, prompt string, tools []string) error
	// Count that goes up each time the session's prompt, or those of every session of its profile, is asked to be built again
	PromptEpoch(ctx context.Context, id string) (int64, error)
	// Asks the session to build its prompt again, returning 1 when it holds one and 0 when it does not
	RefreshPrompts(ctx context.Context, id string) (int64, error)
	// Asks every session of the profile to build its prompt again, returning how many hold one
	RefreshProfile(ctx context.Context, profile string) (int64, error)
	// Finds stored prompts missing the guidance the tools they were built with call for, the texts expected of a prompt with those tools,
	// and clears them on apply: of the session the request names, otherwise of every session of its profile, otherwise of every session
	RepairPrompts(ctx context.Context, request *sessionsv1.RepairPromptsRequest, expected func(tools []string) []string) (*sessionsv1.RepairPromptsResponse, error)
}

// Cleanup and care of the store
type Upkeep interface {
	Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	Archive(ctx context.Context, filter *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error)
	// How much the store keeps of the sessions of the profile, of every profile for none, with the size and file of the store itself
	Stats(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error)
	// Runs a task on the store, telling progress line by line. A task refused while other processes hold the store fails with a HeldError
	// when its force would go past them, and with a plain refusal when nothing may
	Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, progress Progress) error
}

// Refusal of a task that changes the store while other processes hold it, which the task's force goes past
type HeldError struct {
	Text string
}

func (e *HeldError) Error() string { return e.Text }

// What Maintain returns for a task that found nothing to do, so running it would change nothing: a success, its text the line that says so
type Unneeded struct {
	Text string
}

func (e *Unneeded) Error() string { return e.Text }

// Messages sent to sessions, kept until their turn settles so a turn cut short is known when its process is gone. A session taken over
// from a dead owner has that owner's started admissions marked lost and its queued ones moved to this process
type Admissions interface {
	// Records a message sent to the session this process runs, queued for its turn, under the id given, otherwise one of its own
	Admit(ctx context.Context, admission *sessionsv1.Admission) error
	// Marks the admission's turn started, a lost one's again
	Begin(ctx context.Context, id string) error
	// Settles the admission whose turn ended or whose message will not be sent. A settled admission is not kept
	Settle(ctx context.Context, id string) error
	// Admissions not settled: queued, started or lost
	Pending(ctx context.Context, session string) ([]*sessionsv1.Admission, error)
	// Stranded returns unsettled admissions for sessions that are not running in any live process, for the server to take up
	Stranded(ctx context.Context) ([]*sessionsv1.Admission, error)
	Discard(ctx context.Context, session string, ids []string) ([]string, error)
}

// What insights read of sessions without reading all of their messages
type Tallies interface {
	// How many times each tool was called, by its name, in the messages of the sessions of the ids that the user sees, as Messages reads
	// them for Display. Read is how many of the sessions it read
	ToolCalls(ctx context.Context, ids []string) (calls map[string]int64, read int, err error)
	// What each model and helper task of the sessions of the ids took, as RecordUsage kept it
	Usages(ctx context.Context, ids []string) ([]insights.Row, error)
	// Calls of the tools of the names among the messages of the sessions of the ids that the user sees, and those messages by who wrote
	// them
	Calls(ctx context.Context, ids, names []string) ([]Called, insights.Roles, error)
}

// What context compression keeps: its failures, the compacted transcript and the chain of sessions it continues into. Only the process
// that runs a session compresses it
type Compression interface {
	// Failure that holds compression off until the time, and how many fallbacks and ineffective passes came in a row
	CompressionCooldown(ctx context.Context, id string) (Cooldown, error)
	SetCompressionCooldown(ctx context.Context, id string, cooldown Cooldown) error
	// Folds the active messages up to and with the one given away, still shown but no longer sent to the model, and stores the messages
	// given after them in their place for the model. The first summary among those takes the uids of the folded ones as absorbed. Messages
	// at the start of those given that carry the id of one stored stay as they are, and those stored since the summary was made follow it.
	// Revision is the session's transcript revision as TranscriptMark gave it before the messages summarized were read: a session edited in
	// place since is refused with ErrStale
	Compact(ctx context.Context, id string, through, revision int64, messages []*sessionsv1.Message) error
	// Ends the session for compression and starts its continuation, a child holding the messages given. Refused with ErrStale when the
	// session was edited in place since the revision, or was continued already
	Continue(ctx context.Context, id string, revision int64, child *sessionsv1.Session, messages []*sessionsv1.Message) (*sessionsv1.Session, error)
	// Newest continuation of the session, itself when it has none
	Tip(ctx context.Context, id string) (string, error)
	// Sessions of the compression chain the session is in, oldest first
	Lineage(ctx context.Context, id string) ([]string, error)
}

// Cooldown holds the failures of compression in a row and how long they hold it off. Compressions is how many times the session's
// conversation was compressed so far, which the store counts as each compression is stored and SetCompressionCooldown never changes.
type Cooldown struct {
	Until            time.Time
	Error            string
	FallbackStreak   int
	IneffectiveCount int
	RecoveryDeadline time.Time
	OverloadStreak   int
	Compressions     int
}

// Start of the keys of a profile's chats, which the stores move and remove a profile's chats by: agent:main: for the default profile,
// agent:main~: for one named main
func ChatNamespace(profile string) string {
	switch profile {
	case "default":
		return "agent:main:"
	case "main":
		return "agent:main~:"
	}
	return "agent:" + profile + ":"
}

// Key of a chat of the profile: its namespace, then the app, the kind of chat, the chat and whatever else tells its conversations apart,
// such as a thread or a person, empty parts left out
func ChatKey(profile string, parts ...string) string {
	key := ChatNamespace(profile)
	first := true
	for _, part := range parts {
		if part == "" {
			continue
		}
		if !first {
			key += ":"
		}
		key, first = key+part, false
	}
	return key
}

// Failures the cleanup of a long chat before a reply keeps with the session of the chat where they hold off that cleanup alone, never the
// summaries of a reply, which have limits of their own: the summary model stayed silent past the cleanup's limit, or the cleanup ended
// with the chat as long as it was
const (
	CleanupStalled   = "Summarizing this chat before a reply was abandoned because the summary model was silent for too long."
	CleanupFruitless = "Summarizing this chat before a reply did not shorten it."
)

// Whether the failure kept with a session holds off the cleanup of its chat before a reply alone
func CleanupOnly(failure string) bool {
	return strings.HasPrefix(failure, CleanupStalled) || strings.HasPrefix(failure, CleanupFruitless)
}

// What the chat apps keep with sessions: where each chat routes and what else they keep of it, the sessions handed over to an app, and
// the failures of the cleanup of their long chats
type Gateway interface {
	// Entries of a scope by the key of each chat, each the JSON the chat apps keep: the chats of an app under its name, and what else is
	// kept of them, such as what was said there, under scopes of their own
	Routes(ctx context.Context, scope string) (map[string]string, error)
	SetRoute(ctx context.Context, scope, key, entry string) error
	DeleteRoute(ctx context.Context, scope, key string) error
	// Newest session of a chat, empty when none
	PeerSession(ctx context.Context, source string, peer *sessionsv1.Peer) (string, error)
	// Has the session wait to be handed over to the app
	RequestHandoff(ctx context.Context, id, platform string) error
	// Sessions of the profile waiting to be handed over to the app, oldest first, claimed by the caller
	ClaimHandoffs(ctx context.Context, profile, platform string) ([]string, error)
	// Has the sessions of the profile wait again that were claimed for the app and never finished, as whatever claimed them ended before
	// it took them over. How many
	ReclaimHandoffs(ctx context.Context, profile, platform string) (int, error)
	// Has the session claimed for the app wait again, as the icebath it was handed over from still lets go of it
	ReturnHandoff(ctx context.Context, id string) error
	FinishHandoff(ctx context.Context, id, failure string) error
	// Counts a failure of the cleanup of the chat of the key before a reply, or forgets those counted once one shortened the chat; how
	// many failed in a row since
	HygieneFailures(ctx context.Context, key string, failed bool) (int, error)
	// Chats whose keys start with the namespace that had cleanups fail, each with how many failed in a row
	HygieneStreaks(ctx context.Context, namespace string) (map[string]int, error)
}

type Registrant interface {
	// Stores the registrant keeps sessions in, by name, none for one that only imports the sessions of other agents
	Stores() map[string]Store
}

// Described is a store that describes itself in the storage picker with a title and an About text
type Described interface {
	Title() string
	About() string
}

type Registry struct {
	registrants []Registrant
	starts      []func(ctx context.Context)
	releases    []func(ctx context.Context, session string)
	// Refusals of a write of a session by the window of the request, such as one another window of this server holds. The host's keeps them
	guards []func(ctx context.Context, session string) error
	// places has the functions that choose a profile's default folder for new sessions, kept by the host's own registry
	places []func(cfg *config.Config) string
	// What hears that this process took a session to run or let one go, kept by the host's own registry
	owning []func()
	// Host the registry is nested in, nil for the host's own
	host *Sessions
	// Hook points of the host's own registry, which hear of the sessions taken out of the store
	hooks *hooks.Hooks
	// What the server has to tell the user, by profile, read once by each window. nil until the server hands it over
	notices atomic.Pointer[server.Notices]
	// This process's record among the processes of the settings folder, nil until it is handed over
	self atomic.Pointer[running.Self]
}

// This process's record among the processes of the settings folder, nil when it has none: then it runs no session
func (r *Registry) Self() *running.Self {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Self()
	}
	return r.self.Load()
}

// Key of this process among the processes of the settings folder, empty when it has none
func (r *Registry) Key() string {
	if self := r.Self(); self != nil {
		return self.Key()
	}
	return ""
}

// Tells the user something once, such as a session database set aside: every window shows it once, the command line prints it when its
// command ends
func (r *Registry) Tell(text string) {
	r.TellIn("", text)
}

// Tells the user on the profile something once, such as the result of a scheduled job: only the windows and commands of that profile
// are shown it, so no profile hears of another's
func (r *Registry) TellIn(profile, text string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.TellIn(profile, text)
		return
	}
	if n := r.notices.Load(); n != nil {
		n.Tell(profile, text)
	}
}

// What the reader, a window by its id, has not read yet of what there is to tell the user on the profile, oldest first: what every
// profile is told and what the profile is. A reader that names none, such as a command, reads them all
func (r *Registry) Read(profile, reader string) []string {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Read(profile, reader)
	}
	if n := r.notices.Load(); n != nil {
		return n.Read(profile, reader)
	}
	return nil
}

// Tells the session hooks of sessions taken out of the store by a delete, a prune, an archive or a sweep: the profile of the settings they
// were of, every one taken, why, and the one asked for when there was one
func (r *Registry) Deleted(ctx context.Context, cfg *config.Config, ids []string, reason, primary string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Deleted(ctx, cfg, ids, reason, primary)
		return
	}
	unique := slices.Sorted(slices.Values(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })))
	unique = slices.Compact(unique)
	if len(unique) == 0 || !r.hooks.Has(cfg, hooks.SessionDelete) {
		return
	}
	event := hooks.Deleted{Session: unique[0], Reason: reason, Profile: hooks.Optional(cfg.Profile())}
	if slices.Contains(unique, primary) {
		event.Session = primary
	}
	if len(unique) > 1 {
		event.IDs = unique
	}
	r.hooks.Fire(context.WithoutCancel(ctx), cfg, event)
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Runs the function once a long-lived server starts, such as the agent picking up turns cut short
func (r *Registry) OnStart(start func(ctx context.Context)) {
	r.starts = append(r.starts, start)
}

// Runs the function as a session is closed or deleted, to let go of what it holds outside the store, such as the shell its commands ran in
func (r *Registry) OnRelease(release func(ctx context.Context, session string)) {
	r.releases = append(r.releases, release)
}

// Has the function called each time this process takes a session to run or lets one go, such as the profiles finding again the ones its
// sessions run on. It returns at once and waits on nothing
func (r *Registry) OnOwning(owning func()) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnOwning(owning)
		return
	}
	r.owning = append(r.owning, owning)
}

// Tells every function given to OnOwning that this process took a session to run or let one go, as a store does once that is written
func (r *Registry) Owning() {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Owning()
		return
	}
	for _, owning := range r.owning {
		owning()
	}
}

// Has the function refuse a write of a session by the window of a request, such as the agent's gate for a session another window of this
// server holds
func (r *Registry) Guarding(guard func(ctx context.Context, session string) error) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Guarding(guard)
		return
	}
	r.guards = append(r.guards, guard)
}

// Why the window of the request may not write the session, nil when it may: the first refusal of a function given to Guarding
func (r *Registry) Guard(ctx context.Context, session string) error {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Guard(ctx, session)
	}
	for _, guard := range r.guards {
		if err := guard(ctx, session); err != nil {
			return err
		}
	}
	return nil
}

// Placing registers a function that chooses a profile's default folder for new sessions, such as the main folder of the profile's
// project. The first function that returns a folder wins
func (r *Registry) Placing(place func(cfg *config.Config) string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Placing(place)
		return
	}
	r.places = append(r.places, place)
}

// Folder returns the settings profile's default folder for new sessions: the first folder from a Placing function, otherwise the home
// folder
func (r *Registry) Folder(cfg *config.Config) (string, error) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Folder(cfg)
	}
	for _, place := range r.places {
		if dir := place(cfg); dir != "" {
			return dir, nil
		}
	}
	return os.UserHomeDir()
}

// Lets go of what the session holds outside the store, it being closed or deleted: every function given to OnRelease, of this registry,
// the one it is nested in and those nested in that
func (r *Registry) Release(ctx context.Context, session string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Release(ctx, session)
		return
	}
	r.release(ctx, session)
}

func (r *Registry) release(ctx context.Context, session string) {
	for _, release := range r.releases {
		release(ctx, session)
	}
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.release(ctx, session)
		}
	}
}

func (r *Registry) Stores() map[string]Store {
	stores := map[string]Store{}
	for _, registrant := range r.registrants {
		maps.Copy(stores, registrant.Stores())
	}
	return stores
}

func (r *Registry) Store(name string) (Store, error) {
	store, ok := r.Stores()[name]
	if !ok {
		return nil, fmt.Errorf("There is no session storage named %s. Set Storage under Session storage to an available storage.", name)
	}
	return store, nil
}

// Storage the settings of the profile name, as Storage, an option of Session storage, picks it. Refused naming it as the settings write it,
// ${NAME} and all, never the value of a variable it names
func (r *Registry) Of(cfg *config.Config) (Store, error) {
	if store, ok := r.Stores()[cfg.GetString(sessionsconfig.Store)]; ok {
		return store, nil
	}
	return nil, r.unnamed(cfg)
}

// Why the storage the settings name can't be found, naming it as the settings write it, ${NAME} and all, with the variables it names that
// are not set
func (r *Registry) unnamed(cfg *config.Config) error {
	written := strings.TrimSpace(cast.ToString(cfg.Written(sessionsconfig.Store)))
	said := fmt.Sprintf("There is no session storage named %s. Set Storage under Session storage to an available storage.", written)
	if _, setting, ok := cfg.Setting(sessionsconfig.Store); ok {
		if unset := cfg.Unset(setting, written); unset != "" {
			said += " " + unset
		}
	}
	return errors.New(said)
}

// Settings of the profile the session runs on, found in the store the settings name
func (r *Registry) Profile(ctx context.Context, cfg *config.Config, session string) (*config.Config, error) {
	store, err := r.Of(cfg)
	if err != nil {
		return nil, err
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return nil, err
	}
	return cfg.In(found.GetProfile()), nil
}

// Start runs when a long-lived server starts: every registrant's Start method, then the functions given to OnStart
func (r *Registry) Start(ctx context.Context) {
	for _, registrant := range r.registrants {
		if starter, ok := registrant.(interface{ Start(ctx context.Context) }); ok {
			starter.Start(ctx)
		}
	}
	for _, start := range r.starts {
		go start(ctx)
	}
}

func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.registrants) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

type Sessions struct {
	Registry
	config  *config.Config
	once    sync.Once
	insight insighting
}

func New(cfg *config.Config, points *hooks.Hooks) *Sessions {
	s := &Sessions{config: cfg}
	s.Registry.hooks = points
	sessionsconfig.Register(cfg, func() []config.Option {
		var options []config.Option
		stores := s.Stores()
		for _, name := range slices.Sorted(maps.Keys(stores)) {
			option := config.Option{Value: name, Title: name}
			if described, ok := stores[name].(Described); ok {
				option.Title, option.About = described.Title(), described.About()
			}
			options = append(options, option)
		}
		return options
	})
	cfg.Guard(sessionsconfig.AutoPrune, config.Guard{Write: func(cfg *config.Config, _ string, value any) (bool, error) {
		return true, SetAutoPrune(cfg, value)
	}})
	return s
}

// Adds a registrant. A registry nested in the host hands the host's own what it is given: notices, folders, releases and deletes
func (s *Sessions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Hands the store this process's record, which every session it runs is owned by
func (s *Sessions) Noticing(n *server.Notices) {
	s.Registry.notices.Store(n)
}

// Hands the store this process's record, which every session it runs is owned by
func (s *Sessions) Running(self *running.Self) {
	s.Registry.self.Store(self)
}

// Store sessions are kept in
func (s *Sessions) Current() (Store, error) {
	return s.Of(s.config)
}

// Starts the work of a long-lived server once
func (s *Sessions) Start(ctx context.Context) {
	s.once.Do(func() { s.Registry.Start(ctx) })
}

// Deletes the sessions of a deleted profile and what the gateway keeps of its chats
func (s *Sessions) Delete(profile string) error {
	store, err := s.Current()
	if err != nil {
		return err
	}
	return store.Clear(context.Background(), profile)
}

// Moves the sessions of a renamed profile and what the gateway keeps of its chats to its new name. Moving what moved already is no
// failure
func (s *Sessions) Move(old, renamed string) ([]string, error) {
	store, err := s.Current()
	if err != nil {
		return nil, err
	}
	return nil, store.Rekey(context.Background(), old, renamed)
}

// Refusal to load a session back that holds more messages than the resume limit
func TooLong(count, limit int64) error {
	return fmt.Errorf("This session has %s messages, more than the %s that can be reopened safely. Start a new session and keep a copy with "+
		"Export in /storage, or raise Reopen limit there.", strs.Number(float64(count)),
		strs.Number(float64(limit)))
}

// Refusal to export a session in memory that holds more messages than the export limit
func TooLarge(id string, limit int64) error {
	return fmt.Errorf("The session %s has more than %s messages, the JSON export limit. Export it as Markdown with "+
		"Export in /storage, or raise Export limit there.", id, strs.Number(float64(limit)))
}

type resumeKey struct{}

// Context of an app run that opens the session in place of a new session
func WithResume(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, resumeKey{}, id)
}

// Session the app run was asked to open, empty for none
func Resumed(ctx context.Context) string {
	id, _ := ctx.Value(resumeKey{}).(string)
	return id
}
