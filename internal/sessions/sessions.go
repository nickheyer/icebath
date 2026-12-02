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
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var ErrNotFound = connect.NewError(connect.CodeNotFound, "There is no such session. Your sessions are in /sessions.")

// Who set a title, least authority first: a title is only replaced by one of the same authority or more, a person's always
const (
	TitleDerived = "derived"
	TitleLLM     = "llm"
	TitleUser    = "user"
)

// Why a session ended
const (
	// The person started a new session in its window
	EndNewSession = "new_session"
	// It went on in a child session holding its summary
	EndCompression = "compression"
	// A process that died left it open
	EndOrphan = "startup_orphan_reap"
	// Its last window went away and it sat idle
	EndDisconnected = "ws_orphan_reap"
	// The server closed it to stay under its live session limit, or as it stopped
	EndClosed = "agent_close"
	// The person closed it from the sessions screen
	EndUserClosed = "tui_close"
	// A messaging chat was reset, switched to another session, or its session expired after sitting idle, a day, or suspended
	EndReset         = "session_reset"
	EndSwitch        = "session_switch"
	EndIdle          = "idle"
	EndDaily         = "daily"
	EndSuspended     = "suspended"
	EndResumeExpired = "resume_pending_expired"
	// It was imported from another agent, ended as it came
	EndImported = "imported"
)

// Whether a session that ended for the reason was left on purpose, its conversation over: a new session or a reset chat
func Boundary(reason string) bool {
	switch reason {
	case EndNewSession, EndReset, EndSwitch, EndIdle, EndDaily, EndSuspended, EndResumeExpired:
		return true
	}
	return false
}

// Title of the hidden session a bot's chat lives in, whose name is its identity: it is never renamed and keeps its title from others
const BotChat = "Bot Chat"

// Messages of a session a read returns
type View int

const (
	// What the model is sent: the active messages
	Model View = iota
	// What the person sees: the active messages and those compaction folded away
	Display
	// Every message, rewound ones too
	All
)

// Change of a session's record; nil fields are left as they are
type Change struct {
	// Model and provider a turn runs on, and their address as the settings it was read from write it, every ${NAME} kept
	Model, Provider, BaseURL *string
	// Working directory and its git facts
	Directory, GitBranch, GitRoot *string
	// What the session is doing now, which also moves its last activity; empty clears it
	Activity *string
	Yolo     *bool
	// Keys merged into the model settings of the session, a nil value removing its key
	ModelConfig map[string]any
	Peer        *sessionsv1.Peer
	Source      *string
}

// Who may write a session's transcript: the holder of its turn lease, a compressor holding its lock
type Guard struct {
	Turn        string
	Compression string
}

// Messages around one of a session's messages
type Window struct {
	Messages      []*sessionsv1.Message
	Before, After int
	// Messages of the session before and after the window, nearest last and first, when asked for
	Start, End []*sessionsv1.Message
}

// Process serving sessions out of the store, whose beat says it is alive
type Backend struct {
	ID      string
	PID     int
	Started time.Time
	Profile string
	Host    string
}

// Store of sessions and their messages, shared by every process that opens it
type Store interface {
	Records
	Transcripts
	Prompts
	Upkeep
	Coordination
	Admissions
	Compression
	Gateway
	// Tells the channel the ids of sessions as they are made, changed or deleted, none for when anything may have changed, until stop
	Subscribe() (changes <-chan []string, stop func())
}

// What model calls ran on: the model, and the provider and address that billed them as the settings write them, every ${NAME} kept; an
// empty provider is the session's own
type Billing struct {
	Model, Provider, BaseURL string
}

// Session records
type Records interface {
	Create(ctx context.Context, session *sessionsv1.Session) (*sessionsv1.Session, error)
	Get(ctx context.Context, id string) (*sessionsv1.Session, error)
	// Session of the profile an id, the unique start of one among the profile's, or a title names, a title followed to its newest numbered
	// continuation. An empty profile takes a session of any profile, and of a title the newest of any that holds it
	Resolve(ctx context.Context, profile, ref string) (*sessionsv1.Session, error)
	// Session of the profile a title alone names, followed to its newest numbered continuation; any profile's when none is given
	Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error)
	// Sessions the filter matches, and whether more do than its limit let through
	List(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Sets the title at the authority of its source, returning the title stored: empty when one of more authority holds the session
	SetTitle(ctx context.Context, id, title, source string) (string, error)
	// Title after the base not yet taken among the profile's sessions: the base itself, else the base numbered one past its highest
	NextTitle(ctx context.Context, profile, base string) (string, error)
	// Deletes the session, the sessions it continued and those it delegated to, returning them all
	Delete(ctx context.Context, id string) ([]string, error)
	Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error)
	Update(ctx context.Context, id string, change Change) error
	// Runs the session on another profile from now on, with the whole compression chain it is in and the sessions its agents delegated to; a
	// title the profile holds already is numbered anew
	Move(ctx context.Context, id, profile string) error
	// Deletes every session run on the profile, and what the gateway keeps of its chats
	Clear(ctx context.Context, profile string) error
	// Moves every session of a renamed profile, the keys of its chats and its routes to its new name
	Rekey(ctx context.Context, old, renamed string) error
	// Marks the session ended, keeping the first reason it was ended for
	End(ctx context.Context, id, reason string) error
	Reopen(ctx context.Context, id string) error
	Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error)
	// Counts what calls of the session took, by what they ran on and the helper task they ran for, empty for its own turns; a usage whose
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
	// Stores the messages at the end of the session, giving each its id, time and uid
	Append(ctx context.Context, id string, guard Guard, messages ...*sessionsv1.Message) error
	// Takes back the user's message and everything after it, returning how many messages went
	Rewind(ctx context.Context, id string, message int64) (int, error)
	// Replaces what is kept of the messages a person sent the session under the id a chat app knows them by, and of every copy of them a
	// branch or a compaction made: their text becomes the text given and what they carried is dropped. Reworded names lines that other
	// messages of the person's quote, such as what a chat of several people was shown of a message, each with what takes its place.
	// It gives the messages that changed as they now stand in the session, none when it holds nothing of the kind
	Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error)
	Around(ctx context.Context, id string, message int64, window, bookend int, roles []sessionsv1.Role) (Window, error)
	// Messages the user sent, newest first
	Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error)
	Search(ctx context.Context, search *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error)
	// Rebuild of the search index under way, nil when it is complete: searches meanwhile scan the messages it has yet to reach
	Indexing(ctx context.Context) (*sessionsv1.Indexing, error)
	// Session a message belongs to, and the message, rewound or folded away by compaction as well; ErrNotFound when there is none
	Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error)
	Export(ctx context.Context, export *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error)
	Import(ctx context.Context, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error)
}

// A store that lists the sessions whose model settings hold a key without reading the others, for a caller that looks at those alone
type HoldingLister interface {
	// Sessions the filter matches as List finds them, in its order, whose model settings hold the key with a value other than null, none
	// carrying its preview; the filter's limit and offset are left out, so every one of them is listed
	Holding(ctx context.Context, filter *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error)
}

// A store that lists the sessions the agents of some sessions delegated to without reading the others
type DelegatedLister interface {
	// Sessions the filter matches as List finds them, in its order, whose model settings say one of the parents delegated to them, none
	// carrying its preview; the filter's limit and offset are left out, so every one of them is listed
	Delegated(ctx context.Context, filter *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error)
}

// A store that counts the messages of a session a person sees without reading them
type ShownCounter interface {
	// How many messages Messages reads of the session for Display, 0 for no session of the id
	Shown(ctx context.Context, id string) (int, error)
}

// How many messages of the session a person sees, as Messages reads them for Display: counted by the store when it can, else, or when its
// count failed, read
func ShownCount(ctx context.Context, store Store, id string) (int, error) {
	if counter, ok := store.(ShownCounter); ok {
		if n, err := counter.Shown(ctx, id); err == nil {
			return n, nil
		}
	}
	messages, err := store.Messages(ctx, id, Display)
	return len(messages), err
}

// A store that tells where the transcript of a session stands without reading it
type TranscriptMarker interface {
	// How many messages the session stores, rewound and folded ones too, the highest id among them, 0 for none, and a count that every edit
	// in place of one of them moves. Of one database the three stay the same only while the messages do: a message stored takes an id past
	// every id the database gave before, one taken out lowers the count, and an edit moves the third. ErrNotFound for no session of the id
	TranscriptMark(ctx context.Context, id string) (count, last, revision int64, err error)
}

// A store that tells the newest message of many sessions at once
type HeadReader interface {
	// Highest id of the messages each session of the ids stores, rewound and folded ones too; a session that stores none, or an id of no
	// session, is not in the map
	Heads(ctx context.Context, ids []string) (map[string]int64, error)
}

// A store that names the database it reads, so what is kept of its answers is told apart from what another database answered
type DatabaseNamer interface {
	// Name of the database open now, which no other database the store opens while the process runs shares, nor the same file opened
	// again; the name changes as the store lets go of a file and as it opens one
	Database() string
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
	// and clears them on apply: of the session the request names, else of every session of its profile, else of every session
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

// What lets several processes share the store: one turn at a time per session, and beats of the processes serving it
type Coordination interface {
	// Takes the session for one turn of the holder, false while another holder has it
	AcquireTurn(ctx context.Context, id, holder string, ttl time.Duration) (bool, error)
	RefreshTurn(ctx context.Context, id, holder string, ttl time.Duration) (bool, error)
	ReleaseTurn(ctx context.Context, id, holder string) error
	Beat(ctx context.Context, backend Backend) error
	EndBeat(ctx context.Context, id string) error
	Backends(ctx context.Context) ([]Backend, error)
	// Ends the sessions of the sources a process that died left open and idle past the window, returning them
	SweepOrphans(ctx context.Context, sources []string, idle time.Duration) ([]string, error)
}

// Messages sent to sessions, kept until their turn settles so a turn cut short is known when the server starts again
type Admissions interface {
	// Records a message sent to the session by the backend, queued for its turn
	Admit(ctx context.Context, session, text, backend string) (*sessionsv1.Admission, error)
	// Marks the admission's turn started by the backend, a lost one's again
	Begin(ctx context.Context, id, backend string) error
	Settle(ctx context.Context, id, outcome string) error
	// Admissions not settled: queued, started or lost
	Pending(ctx context.Context, session string) ([]*sessionsv1.Admission, error)
	// Turns started by backends no longer alive become lost; returns every lost one and the messages those backends left queued
	Recover(ctx context.Context, alive []string) ([]*sessionsv1.Admission, error)
	Discard(ctx context.Context, session string, ids []string) ([]string, error)
}

// What context compression keeps: its lock, its failures, the compacted transcript and the chain of sessions it continues into
type Compression interface {
	AcquireCompression(ctx context.Context, id, holder string, ttl time.Duration) (bool, error)
	RefreshCompression(ctx context.Context, id, holder string, ttl time.Duration) (bool, error)
	ReleaseCompression(ctx context.Context, id, holder string) error
	CompressionHolder(ctx context.Context, id string) (string, error)
	// Failure that holds compression off until the time, and how many fallbacks and ineffective passes came in a row
	CompressionCooldown(ctx context.Context, id string) (Cooldown, error)
	SetCompressionCooldown(ctx context.Context, id string, cooldown Cooldown) error
	// Folds the active messages up to and with the one given away, still shown but no longer sent to the model, and stores the messages
	// given after them in their place for the model; the first summary among those takes the uids of the folded ones as absorbed. Messages
	// at the start of those given that carry the id of one stored stay as they are
	Compact(ctx context.Context, id string, through int64, messages []*sessionsv1.Message, guard Guard) error
	// Ends the session for compression and starts its continuation, a child holding the messages given
	Continue(ctx context.Context, id string, child *sessionsv1.Session, messages []*sessionsv1.Message) (*sessionsv1.Session, error)
	// Newest continuation of the session, itself when it has none
	Tip(ctx context.Context, id string) (string, error)
	// Sessions of the compression chain the session is in, oldest first
	Lineage(ctx context.Context, id string) ([]string, error)
}

// Failures of compression in a row and how long they hold it off
type Cooldown struct {
	Until            time.Time
	Error            string
	FallbackStreak   int
	IneffectiveCount int
	RecoveryDeadline time.Time
	OverloadStreak   int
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
	CleanupStalled   = "The cleanup of this chat before a reply was given up, as the summary model stayed silent too long."
	CleanupFruitless = "The cleanup of this chat before a reply left the chat as long as it was."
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
	// it took them over; how many
	ReclaimHandoffs(ctx context.Context, profile, platform string) (int, error)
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

// A store that names itself where a person picks one: its title and what it keeps sessions in
type Described interface {
	Title() string
	About() string
}

type Registry struct {
	registrants []Registrant
	starts      []func(ctx context.Context)
	releases    []func(ctx context.Context, session string)
	// Functions that name the folder a new session of a profile starts in when nothing names one, kept by the host's own registry
	places []func(cfg *config.Config) string
	// Host the registry is nested in, nil for the host's own
	host *Sessions
	// Hook points of the host's own registry, which hear of the sessions taken out of the store
	hooks *hooks.Hooks
	// What the host's own registry has to tell the person, oldest first, until the app or the command line shows it
	told    sync.Mutex
	notices []notice
}

// Something to tell the person once, and the profile it is of, empty for one every profile is told
type notice struct {
	profile, text string
}

// Tells the person something once, such as a session database set aside: the app shows it in the chat in front, the command line prints it
// when its command ends
func (r *Registry) Tell(text string) {
	r.TellIn("", text)
}

// Tells the person on the profile something once, such as the result of a scheduled job: only a window or a command of that profile is
// shown it, so no profile hears of another's
func (r *Registry) TellIn(profile, text string) {
	if r.host != nil {
		r.host.Registry.TellIn(profile, text)
		return
	}
	r.told.Lock()
	defer r.told.Unlock()
	if told := (notice{profile: profile, text: text}); !slices.Contains(r.notices, told) {
		r.notices = append(r.notices, told)
	}
}

// What there is to tell the person on the profile, oldest first, each handed out once: what every profile is told and what the profile is
func (r *Registry) Notices(profile string) []string {
	if r.host != nil {
		return r.host.Registry.Notices(profile)
	}
	r.told.Lock()
	defer r.told.Unlock()
	var out []string
	r.notices = slices.DeleteFunc(r.notices, func(n notice) bool {
		if n.profile != "" && n.profile != profile {
			return false
		}
		out = append(out, n.text)
		return true
	})
	return out
}

// Tells the session hooks of sessions taken out of the store by a delete, a prune, an archive or a sweep: the profile of the settings they
// were of, every one taken, why, and the one asked for when there was one
func (r *Registry) Deleted(ctx context.Context, cfg *config.Config, ids []string, reason, primary string) {
	if r.host != nil {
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

// Has the function name the folder a new session of a profile starts in when nothing names one, such as the main folder of the project the
// profile works in; the first function that names one wins
func (r *Registry) Placing(place func(cfg *config.Config) string) {
	if r.host != nil {
		r.host.Registry.Placing(place)
		return
	}
	r.places = append(r.places, place)
}

// Folder a new session of the profile of the settings starts in when nothing names one: what a function given to Placing names, else the
// home folder
func (r *Registry) Folder(cfg *config.Config) (string, error) {
	if r.host != nil {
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
	if r.host != nil {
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
		return nil, fmt.Errorf("There is no session storage named %s. Storage, an option of Session storage, picks one.", name)
	}
	return store, nil
}

// Storage the settings of the profile name, as Storage, an option of Session storage, picks it; refused naming it as the settings write it,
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
	said := fmt.Sprintf("There is no session storage named %s. Storage, an option of Session storage, picks one.", written)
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

// What runs when a long-lived server starts: the start of every registrant that has one, then the functions given to OnStart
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

// Adds a registrant; a registry nested in the host hands the host's own what it is given: notices, folders, releases and deletes
func (s *Sessions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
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

// Moves the sessions of a renamed profile and what the gateway keeps of its chats to its new name
func (s *Sessions) Rename(old, renamed string) error {
	store, err := s.Current()
	if err != nil {
		return err
	}
	return store.Rekey(context.Background(), old, renamed)
}

// Refusal to load a session back that holds more messages than the resume limit
func TooLong(count, limit int64) error {
	return fmt.Errorf("This session has %s messages, more than the %s that can be reopened safely. Start a new session and keep a copy with "+
		"Export in /storage, or raise Reopen limit there.", strs.Number(float64(count)),
		strs.Number(float64(limit)))
}

// Refusal to export a session in memory that holds more messages than the export limit
func TooLarge(id string, limit int64) error {
	return fmt.Errorf("The session %s has more than %s messages, the most a JSON export holds. Export it as Markdown with "+
		"Export in /storage, or raise Export limit there.", id, strs.Number(float64(limit)))
}

type resumeKey struct{}

// Context of an app run that opens the session in place of a new chat
func WithResume(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, resumeKey{}, id)
}

// Session the app run was asked to open, empty for none
func Resumed(ctx context.Context) string {
	id, _ := ctx.Value(resumeKey{}).(string)
	return id
}
