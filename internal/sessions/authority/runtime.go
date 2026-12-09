package authority

import (
	"context"
	"reflect"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Runtime is the runtime authority of a store over the sessions it keeps: the receipted mutation commands, the deferred and chat picks,
// the refresh of frozen launch settings, the viewer closes, the ends that wait for the input ledger, and the reads of retirement and of
// what a delete reaches. Every verb is one transaction. A verb that takes an epoch refuses a retired one as stale_epoch before it reads
// anything else, except EndAfterSettlement, which answers false, and a process gets its epoch from Epochs.
type Runtime interface {
	// PrepareMutation runs the checks of Mutate up to and including the guard, and then reads the local snapshot that the process
	// running the session prepares a commit from. A session without a local receipt refuses runtime_coordination_required, and work on
	// the session or on its target refuses session_busy or unknown_execution. A branch needs both sessions idle, so queued input also
	// refuses session_busy. An exact retry returns its receipt as a Mutated with Replayed set in place of the snapshot. When the error is
	// nil, exactly one of the two results is set.
	PrepareMutation(ctx context.Context, epoch Epoch, request MutationRequest) (*LocalSnapshot, *Mutated, error)
	// Mutate commits one command and its receipt in one write. Before the write it runs MutationRequest.Check. In the write, in this
	// order: the epoch; the receipt, where an exact retry returns its stored result with Replayed set and no Gone, also with a stale
	// revision or a refusing guard, and the identity of a receipt with another digest refuses admission_conflict; the session, not_found
	// when it is missing, except for an import; the revision, revision_conflict; the generation when one is sent, stale_generation; for a
	// delete, the walk of its targets; the guard; the history write; the command with its own checks; then the revision of every session
	// the command changed moves forward by one, and the receipt is stored. A failure at any step writes nothing. A delete with KeepPinned
	// refuses session_pinned after its walk and before its idle check when a session of the walk is pinned. The result holds
	// session_id, revision (the new revision), execution_generation, operation and the fields the command answers with. Gone names the
	// deleted sessions of a delete, and the archived sessions of an archive that found the session not archived.
	Mutate(ctx context.Context, epoch Epoch, mutation Mutation) (Mutated, error)
	// DeferPick keeps a model or reasoning pick that a running turn held back in the deferred slot of the session, for the next turn
	// boundary, with a receipt under key and digest from MutationKey. Before the write it runs DeferredPick.Check. In the write: the
	// epoch; an exact retry returns its receipt; the session, not_found. A reasoning pick replaces the level in the slot, also the level
	// a deferred model pick carries, and a model pick replaces the model and keeps an older level only when it carries none. The
	// receipt holds session_id, operation, status (DeferredStatus), the picked model or effort, revision and execution_generation, where
	// the model of a model pick is Shown when it is set.
	DeferPick(ctx context.Context, epoch Epoch, key, digest, session string, pick DeferredPick) (map[string]any, error)
	// ForgetDeferredPick deletes the deferred slot of the session while it still holds exactly stored. It has no epoch fence.
	ForgetDeferredPick(ctx context.Context, session, stored string) error
	// MarkDeferredPickAsked stores the slot with awaiting_confirm set to confirm while it still holds exactly stored. It has no epoch
	// fence, and a stored text that is not a JSON object is an invalid_params refusal.
	MarkDeferredPickAsked(ctx context.Context, session, stored, confirm string) error
	// ReplaceDeferredPick stores pick in canonical JSON as the slot while it still holds exactly stored, and returns that text whether it
	// was stored or not, as the next compare token of the caller. It has no epoch fence, and a pick with no canonical JSON form is an
	// invalid_params refusal.
	ReplaceDeferredPick(ctx context.Context, session, stored string, pick map[string]any) (string, error)
	// PrepareChatPick returns the stored receipt of an exact retry, or else the counters of the session the pick is fenced to. In this
	// order: the epoch; the receipt under key, where another digest refuses admission_conflict; the session, not_found; the revision,
	// revision_conflict; the generation, stale_generation. When the error is nil, exactly one of the two results is set.
	PrepareChatPick(ctx context.Context, epoch Epoch, key, digest, session string, pick ChatPick) (map[string]any, *Counters, error)
	// CommitChatPick runs the checks of PrepareChatPick in one write, moves the revision of the session forward by one, and stores
	// result with the key revision set to the new revision as the receipt, which it returns. An exact retry returns its stored receipt.
	CommitChatPick(ctx context.Context, epoch Epoch, key, digest, session string, pick ChatPick, result map[string]any) (map[string]any,
		error)
	// CommitRefreshedPolicy writes renewed over old as the frozen launch settings of an idle session, the refresh its owner makes after a
	// settings change. In this order: the epoch; the local snapshot; the session and its target idle; the stored settings equal to old
	// and the runtime generation equal to generation, else revision_conflict. It writes renewed, moves the runtime generation forward
	// by one and returns it.
	CommitRefreshedPolicy(ctx context.Context, epoch Epoch, session string, old, renewed map[string]any, generation Generation) (Generation,
		error)
	// StoreViewerClose stores the pending viewer close record of the session under the epoch fence, over any record stored before.
	StoreViewerClose(ctx context.Context, epoch Epoch, session, record string) error
	// ForgetViewerClose deletes the stored close of the session while it is exactly record, under the epoch fence, and reports whether
	// it deleted one.
	ForgetViewerClose(ctx context.Context, epoch Epoch, session, record string) (bool, error)
	// ForgetFinishedViewerCloses deletes, under the epoch fence and in one write, every stored close whose session has a local receipt
	// naming a session that ended other than by compression, while the session has no queued, started or unknown input and neither
	// session has a live worker. It returns how many it deleted.
	ForgetFinishedViewerCloses(ctx context.Context, epoch Epoch) (int, error)
	// EndUnlessLedgerBusy ends the session with reason unless the input ledger or a live worker holds work for the session, for key,
	// for the local chat id of the session or for the owner of its local conversation, where an empty key names no key. It reports true
	// when it ended the session, when the session had ended before, which keeps its first end, and when no such session exists. It has
	// no epoch fence.
	EndUnlessLedgerBusy(ctx context.Context, session, key, reason string) (bool, error)
	// EndAfterSettlement ends the session with reason in one conditional write when the epoch is live, the runtime generation of the
	// session is the generation of settled, the admission is terminal on the session with the epoch and the generation of settled,
	// nothing on the session is pending, and the session is open. Every miss, a retired epoch included, is false and no refusal.
	EndAfterSettlement(ctx context.Context, epoch Epoch, session, admission string, settled Fence, reason string) (bool, error)
	// HasMutationReceipt reports whether a mutation receipt exists for the identity, whatever its digest. An identity text that is not
	// valid is an invalid_params refusal, as ReceiptKey refuses it.
	HasMutationReceipt(ctx context.Context, principal Principal, session, request string) (bool, error)
	// MutationReceipt returns the stored result of the mutation receipt for the identity, or nil and false when none exists.
	MutationReceipt(ctx context.Context, principal Principal, session, request string) (map[string]any, bool, error)
	// DeferredPick returns the deferred slot of the session, and nil when it has none.
	DeferredPick(ctx context.Context, session string) (*StoredPick, error)
	// PolicyPicks returns the policy operations, model, reasoning and workspace, that receipts of the session committed outside a
	// deferral, with the picks its local receipt records, or else with the picks of its branch parent below the revision of the branch.
	PolicyPicks(ctx context.Context, session string) (map[string]bool, error)
	// RetiredSession reports whether the session id carries a retirement marker.
	RetiredSession(ctx context.Context, session string) (bool, error)
	// FirstGeneration walks chain from the generation number start and returns the first generation whose session id is not retired, or
	// is retired and holds the tombstone of pinned, with the title, source and archived flag of its session.
	FirstGeneration(ctx context.Context, chain GenerationChain, pinned *PinnedIdentity, start int) (GenerationPick, error)
	// ExpiringRetirements returns the ids among sessions whose own retirement marker comes from a sweep, which ages out.
	ExpiringRetirements(ctx context.Context, sessions []string) (map[string]bool, error)
	// ViewerClose returns the stored close record of the session and true, and false when it has none.
	ViewerClose(ctx context.Context, session string) (string, bool, error)
	// ViewerCloses returns every stored close, ordered by session and then by record.
	ViewerCloses(ctx context.Context) ([]StoredClose, error)
	// PendingLedgerStatus returns, in one read, the status of an input for key that is not terminal, or else the status of a worker
	// execution on key that is not terminal, and an empty text when there is neither. Among several of one kind, any one may answer.
	PendingLedgerStatus(ctx context.Context, key string) (string, error)
	// DeleteFootprint returns, in one read, what a delete of the session reaches under owner: the targets the delete walks, which are
	// the session first and then, sorted, the sessions of its local conversation, its compression chain both ways within one history
	// owner and its delegated subtrees, and every session whose parent is a target. The targets of a missing session are the session
	// alone. A local receipt lineage on the walk that does not validate refuses storage_unavailable.
	DeleteFootprint(ctx context.Context, session string, owner *OwnerRule) (Footprint, error)
}

// MutationRequest names one receipted change of a session the way its sender sends it.
type MutationRequest struct {
	// Principal sent the request and Request is its request id. With Session they are the identity of the receipt, so the same change
	// sent again answers with the result it had
	Principal Principal
	Session   string
	Request   string
	// Revision is the runtime revision of the session that the sender read, and Generation is the runtime generation, nil when the
	// sender sent none. GenerationRequired names the operations that must send one
	Revision   Revision
	Generation *Generation
	Command    Command
	// Guard is the verdict of the process that runs the session on whether this change may go ahead, nil when it lets it. A set Guard
	// refuses the change with its Refusal after the revision and generation checks and the walk of a delete, but never an exact retry
	Guard *GateRefusal
}

// Check runs the checks of the request that need no store, in the order Mutate runs them: the principal, session and request id
// texts, the expected revision, the command, which ParseMutation must read back from its payload, the expected generation, and the
// generation that GenerationRequired operations must send. Each failure is an invalid_params refusal naming its field.
func (r MutationRequest) Check() error {
	if err := mutationIdentity(r.Principal, r.Session, r.Request); err != nil {
		return err
	}
	if err := r.Revision.Expected(); err != nil {
		return err
	}
	if commandMissing(r.Command) {
		return cmdRefuse("command", "the request carries no command")
	}
	if _, err := ParseMutation(r.Command.Operation(), r.Command.Payload()); err != nil {
		return err
	}
	if r.Generation != nil {
		return r.Generation.Expected()
	}
	if GenerationRequired(r.Command.Operation()) {
		return cmdRefuse("expected_generation", "the "+r.Command.Operation()+" change sends the generation its sender read")
	}
	return nil
}

// Key returns the receipt key and digest of the request from MutationKey, over the payload of its command.
func (r MutationRequest) Key() (key, digest string, err error) {
	if commandMissing(r.Command) {
		return "", "", cmdRefuse("command", "the request carries no command")
	}
	return MutationKey(r.Principal, r.Session, r.Request, r.Command.Operation(), r.Command.Payload(), r.Revision, r.Generation)
}

// Mutation is a MutationRequest with what only its commit reads. Check and Key are the ones of the request.
type Mutation struct {
	MutationRequest
	// History is the history control write that the commit runs after the guard and before the command, nil for none
	History HistoryWrite
	// Prepared is the commit that the process running the session prepared, nil for none. A policy command and a compress need one, and
	// so does a branch of a session whose launch settings have editor MCP servers
	Prepared *PreparedMutation
	// MediaRoot is the folder whose hosted documents a delete records as retired media of the inputs of the deleted sessions, and empty for
	// the retained media root of the profile each deleted session is on. Only a delete reads it, and it is in no payload, so it never enters
	// the digest
	MediaRoot string
	// Owner is the owner rule that History, the parent check of an import and the walk of a delete read stored owners by, nil for none.
	// It is in no payload either
	Owner *OwnerRule
}

// Mutated is what Mutate answers: Result is the result its receipt stores, Replayed is set for an exact retry that answered with the
// stored result, and Gone is set for a delete or a first archive, and never for a replay.
type Mutated struct {
	Result   map[string]any
	Replayed bool
	Gone     *Gone
}

// Gone is the session deleted event that a committed mutation owes the plugins, which the caller fires after the commit: the sessions
// a delete removed, or the sessions a first archive took out of the list.
type Gone struct {
	Sessions []string
	// Reason is GoneDelete or GoneArchive
	Reason string
}

// The reasons of a Gone event.
const (
	GoneDelete  = "delete"
	GoneArchive = "archive"
)

// Counters are the runtime counters of a session: the revision its committed changes move and the generation its turns move.
type Counters struct {
	Revision   Revision
	Generation Generation
}

// LocalSnapshot is what a prepared commit is derived from: Receipt is the receipt of the local conversation in its JSON form, Target
// is the session its new messages go to, and TargetRevision is the runtime revision of that session.
type LocalSnapshot struct {
	Receipt        map[string]any
	Target         string
	TargetRevision Revision
}

// Equal reports whether two snapshots have the same receipt, target and revision, with the JSON values of the receipts compared by
// value. A commit refuses revision_conflict when the snapshot it reads is not equal to the one its commit was prepared from.
func (s LocalSnapshot) Equal(other LocalSnapshot) bool {
	return s.Target == other.Target && s.TargetRevision == other.TargetRevision && jsonx.Equal(s.Receipt, other.Receipt)
}

// PreparedMutation is the commit that the process running a session prepared for a command, against Snapshot. The commit refuses
// revision_conflict when its own snapshot is not equal to Snapshot, and a policy command or a compress without a prepared commit
// refuses runtime_coordination_required. The other fields are what the command reads:
//
//   - model, reasoning, workspace, editor_mcp and edit_policy write Policy as the new frozen launch settings and move the runtime
//     generation forward by one
//   - workspace also writes Git to every session of the conversation, the git identity of its new folder
//   - editor_mcp answers with ToolsChanged and MCPServers
//   - compress summarizes the target in place when InPlace is set, and else starts a continuation, with Messages as the transcript that
//     takes the place of the summarized one, and answers with Summary
//   - branch derives the id of its copy from Request, refuses revision_conflict unless that id is Child and the parent still has the
//     editor MCP servers ParentEditorMCP, and gives the copy EditorMCP, Toolsets and SecretRef in place of what the parent has
type PreparedMutation struct {
	Snapshot LocalSnapshot
	Policy   map[string]any
	Git      GitIdentity
	// ToolsChanged reports whether the tools of the session changed, and MCPServers names its editor MCP servers
	ToolsChanged bool
	MCPServers   []string
	InPlace      bool
	Messages     []*sessionsv1.Message
	// Summary is the summary text of a compress, empty when it made none
	Summary string
	Request string
	Child   string
	// ParentEditorMCP and EditorMCP are the editor MCP selections in their JSON form, empty for none
	ParentEditorMCP string
	EditorMCP       string
	Toolsets        []string
	// SecretRef is the reference to the stored secret that holds the settings of the copy, empty for none
	SecretRef string
}

// GitIdentity is the git identity of a folder: its branch and the root of its repository, each empty when the folder has none.
type GitIdentity struct {
	Branch, Root string
}

// HistoryActor is the signed-in actor of a history control write: the profile it acts in, its subject, the provider:user label of the
// subject from LoginLabel, empty when the subject maps to none, and whether it may create sessions.
type HistoryActor struct {
	Profile, Subject, Login string
	MayCreate               bool
}

// NewHistoryActor returns the actor for subject acting in profile, with the label LoginLabel derives from subject.
func NewHistoryActor(profile, subject string, mayCreate bool) HistoryActor {
	return HistoryActor{Profile: profile, Subject: subject, Login: LoginLabel(subject), MayCreate: mayCreate}
}

// HistoryWrite is the history control write that Mutate runs in its transaction after the guard and before the command: ClaimHistory
// or ImportControl.
type HistoryWrite interface {
	historyWrite()
}

// ClaimHistory binds the history of the session to Actor when no receipt and no history control holds it yet. A session that holds no
// history to claim refuses permission_denied, and nothing of the mutation is written.
type ClaimHistory struct {
	Actor HistoryActor
}

func (ClaimHistory) historyWrite() {}

// ImportControl binds the sessions that an import creates, which do not exist yet, to Actor.
type ImportControl struct {
	Actor    HistoryActor
	Sessions []string
}

func (ImportControl) historyWrite() {}

// DeferredStatus is the status a receipt of a deferred pick holds. A deferred pick is a request until a turn boundary applies it under
// a receipt of its own, so PolicyPicks never counts it.
const DeferredStatus = "deferred"

// DeferredPick is a model or reasoning pick that a running turn held back, kept for the next turn boundary. Command is the ModelPick or
// ReasoningPick, Principal and Request name the pick, and Shown is the model that the receipt of a model pick names in place of the
// picked one, such as the default model a queued reset adopts, where empty names the picked one.
type DeferredPick struct {
	Command   Command
	Principal Principal
	Request   string
	Shown     string
}

// Check refuses as invalid_params a pick whose principal or request id is not an identity text, or whose command is not a valid model or
// reasoning pick.
func (p DeferredPick) Check() error {
	if err := p.Principal.Check(); err != nil {
		return err
	}
	if err := Identity("request_id", p.Request); err != nil {
		return err
	}
	if commandMissing(p.Command) {
		return cmdRefuse("command", "the pick carries no command")
	}
	if operation := p.Command.Operation(); operation != OperationModel && operation != OperationReasoning {
		return cmdRefuse("operation", "only a model or reasoning pick waits for a turn boundary")
	}
	_, err := ParseMutation(p.Command.Operation(), p.Command.Payload())
	return err
}

// DeferredRequest returns the request id that applies a deferred pick at a turn boundary: deferred-pick: followed by the request id of
// the pick. The slot keeps it as the application_id of the pick.
func DeferredRequest(request string) string { return "deferred-pick:" + request }

// StoredPick is the deferred slot of a session. Pick is the stored JSON read back: the principal_id, request_id, payload and
// application_id of a pick, a reasoning entry of the same shape, and awaiting_confirm once the pick was asked about. Stored is the stored
// text, which the compare-and-swap verbs take as their token.
type StoredPick struct {
	Pick   map[string]any
	Stored string
}

// PinnedIdentity is the identity of an exact retry. A retired generation that holds its tombstone stays its own.
type PinnedIdentity struct {
	Principal Principal
	Request   string
}

// GenerationChain is a chain of derived session ids, one for each generation number from 0, that FirstGeneration walks: APIChain,
// RoomChain or LocalChain.
type GenerationChain interface {
	// ID returns the session id of generation n.
	ID(n int) string
	generationChain()
}

// APIChain is the chain of an API session id: generation 0 is Session itself, and every later generation is the id APIGeneration
// derives from Session and the generation number.
type APIChain struct {
	Session string
}

// ID returns APIGeneration of the session and n.
func (c APIChain) ID(n int) string { return APIGeneration(c.Session, n) }

func (APIChain) generationChain() {}

// RoomChain is the chain of the session of a hosted room member, derived by RoomID from Identity: the home install, the room, the
// member and the target profile.
type RoomChain struct {
	Identity [4]string
}

// ID returns RoomID of the identity and n.
func (c RoomChain) ID(n int) string { return RoomID(c.Identity, n) }

func (RoomChain) generationChain() {}

// LocalChain is the chain of a derived local session: at each generation number, the local session id of Profile and Principal for the
// request id GenerationRequest derives from Base.
type LocalChain struct {
	Profile   string
	Principal Principal
	Base      string
}

// ID returns LocalID of the profile, the principal and the request id of generation n.
func (c LocalChain) ID(n int) string {
	return LocalID(c.Profile, c.Principal, GenerationRequest(c.Base, n))
}

func (LocalChain) generationChain() {}

// GenerationRow is the session of a picked generation, as far as the rule that judges a generation spent reads it. Title and Source are
// empty when the session has none.
type GenerationRow struct {
	Title, Source string
	Archived      bool
}

// GenerationPick is the first usable generation of a chain: its generation number, its session id, and its session, nil when no
// session with that id exists.
type GenerationPick struct {
	Number  int
	Session string
	Row     *GenerationRow
}

// Footprint is what a delete of a session reaches: Targets are the sessions the delete removes, the session first and the rest sorted,
// and Children are the sessions whose parent is a target, in no set order.
type Footprint struct {
	Targets  []string
	Children []string
}

// StoredClose is one stored viewer close: the session and its record.
type StoredClose struct {
	Session, Record string
}

// commandMissing reports whether c holds no command: nil, or a nil pointer to a command type
func commandMissing(c Command) bool {
	if c == nil {
		return true
	}
	value := reflect.ValueOf(c)
	return value.Kind() == reflect.Pointer && value.IsNil()
}
