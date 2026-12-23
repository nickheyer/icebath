package authority

import (
	"context"
	"reflect"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Runtime manages receipted session mutations, deferred/chat picks, policy refreshes, viewer closes, session termination, and delete footprints.
// Each method executes in one transaction, and epoch-fenced methods reject retired epochs with stale_epoch before reading (except EndAfterSettlement).
type Runtime interface {
	// PrepareMutation validates a mutation up to its guard and returns the LocalSnapshot (or Mutated with Replayed=true on exact retry).
	// Unreceipted sessions fail with runtime_coordination_required, while active work fails with session_busy or unknown_execution.
	PrepareMutation(ctx context.Context, epoch Epoch, request MutationRequest) (*LocalSnapshot, *Mutated, error)
	// Mutate executes a receipted mutation command atomically, replaying exact retries with Replayed=true and rejecting mismatched digests.
	// Validates epoch, session existence (except import), revision, generation, delete footprint/pins, guard, history write, and command.
	Mutate(ctx context.Context, epoch Epoch, mutation Mutation) (Mutated, error)
	// DeferPick stores a model or reasoning pick in the session's deferred slot for the next turn boundary, returning its receipt.
	DeferPick(ctx context.Context, epoch Epoch, key, digest, session string, pick DeferredPick) (map[string]any, error)
	// ForgetDeferredPick deletes the session's deferred slot if its stored JSON still matches stored verbatim.
	ForgetDeferredPick(ctx context.Context, session, stored string) error
	// MarkDeferredPickAsked sets awaiting_confirm=confirm on the deferred slot if it still matches stored verbatim.
	MarkDeferredPickAsked(ctx context.Context, session, stored, confirm string) error
	// ReplaceDeferredPick atomically replaces the deferred slot with canonical JSON for pick if it matches stored, returning the new text.
	ReplaceDeferredPick(ctx context.Context, session, stored string, pick map[string]any) (string, error)
	// PrepareChatPick returns either an existing retry receipt or the session's current Counters after verifying epoch, revision, and generation.
	PrepareChatPick(ctx context.Context, epoch Epoch, key, digest, session string, pick ChatPick) (map[string]any, *Counters, error)
	// CommitChatPick atomically validates PrepareChatPick checks, increments session revision, and stores result as the receipt.
	CommitChatPick(ctx context.Context, epoch Epoch, key, digest, session string, pick ChatPick, result map[string]any) (map[string]any,
		error)
	// CommitRefreshedPolicy updates frozen launch settings from old to renewed when idle and at generation, advancing runtime generation.
	CommitRefreshedPolicy(ctx context.Context, epoch Epoch, session string, old, renewed map[string]any, generation Generation) (Generation,
		error)
	// StoreViewerClose records a pending viewer close payload for session under epoch, overwriting any prior record.
	StoreViewerClose(ctx context.Context, epoch Epoch, session, record string) error
	// ForgetViewerClose deletes the stored close record for session under epoch if it matches record verbatim, returning whether deleted.
	ForgetViewerClose(ctx context.Context, epoch Epoch, session, record string) (bool, error)
	// ForgetFinishedViewerCloses deletes stored closes for locally receipted sessions ended non-compression without pending work or live workers.
	ForgetFinishedViewerCloses(ctx context.Context, epoch Epoch) (int, error)
	// EndUnlessLedgerBusy sets ended_at and reason on session unless active admissions or live workers exist for session, key, chat ID, or owner.
	EndUnlessLedgerBusy(ctx context.Context, session, key, reason string) (bool, error)
	// EndAfterSettlement ends an open session with reason if epoch is live, generation/fence match settled, and no admissions are pending.
	EndAfterSettlement(ctx context.Context, epoch Epoch, session, admission string, settled Fence, reason string) (bool, error)
	// HasMutationReceipt reports whether any mutation receipt exists for (principal, session, request).
	HasMutationReceipt(ctx context.Context, principal Principal, session, request string) (bool, error)
	// MutationReceipt returns the stored result map for (principal, session, request), or nil and false if absent.
	MutationReceipt(ctx context.Context, principal Principal, session, request string) (map[string]any, bool, error)
	// DeferredPick returns the session's deferred pick slot, or nil if absent.
	DeferredPick(ctx context.Context, session string) (*StoredPick, error)
	// PolicyPicks returns committed non-deferred policy operations (model, reasoning, workspace) for session or its branch parent.
	PolicyPicks(ctx context.Context, session string) (map[string]bool, error)
	// RetiredSession reports whether session has a retirement marker.
	RetiredSession(ctx context.Context, session string) (bool, error)
	// FirstGeneration walks chain from start and returns the first non-retired generation (or pinned tombstone) with its GenerationRow.
	FirstGeneration(ctx context.Context, chain GenerationChain, pinned *PinnedIdentity, start int) (GenerationPick, error)
	// ExpiringRetirements returns the subset of sessions with sweep-originated retirement markers that expire over time.
	ExpiringRetirements(ctx context.Context, sessions []string) (map[string]bool, error)
	// ViewerClose returns the stored close record for session and true, or false if absent.
	ViewerClose(ctx context.Context, session string) (string, bool, error)
	// ViewerCloses returns all stored viewer close records ordered by session then record.
	ViewerCloses(ctx context.Context) ([]StoredClose, error)
	// Abandoned returns the IDs of the open sessions whose owning process stopped without releasing them (a crash or a kill) and that
	// no other running process holds, leaving out subagent sessions and sessions with a stored viewer close. It writes only to release
	// an owner that is not running, judging each owner once in the transaction that releases it; an owner whose liveness cannot be
	// judged counts as running.
	Abandoned(ctx context.Context) ([]string, error)
	// PendingLedgerStatus returns the status of a non-terminal admission or worker execution for key, or "" if idle.
	PendingLedgerStatus(ctx context.Context, key string) (string, error)
	// DeleteFootprint computes all sessions and child sessions reachable by deleting session under owner without mutating the store.
	DeleteFootprint(ctx context.Context, session string, owner *OwnerRule) (Footprint, error)
}

// MutationRequest specifies a receipted session mutation request sent by a caller.
type MutationRequest struct {
	// Principal, Session, and Request uniquely identify the mutation receipt for idempotent retry.
	Principal Principal
	Session   string
	Request   string
	// Revision is the expected runtime revision, and Generation is the expected runtime generation (required for GenerationRequired ops).
	Revision   Revision
	Generation *Generation
	Command    Command
	// Guard supplies an owner-side gate rejection applied after revision/generation checks (but skipped for exact retries).
	Guard *GateRefusal
}

// Check validates identity fields, Revision, Command syntax, and expected_generation before opening a store transaction.
func (r MutationRequest) Check() error {
	if err := mutationIdentity(r.Principal, r.Session, r.Request); err != nil {
		return err
	}
	if err := r.Revision.Expected(); err != nil {
		return err
	}
	if commandMissing(r.Command) {
		return cmdRefuse("command", "request requires a command")
	}
	if _, err := ParseMutation(r.Command.Operation(), r.Command.Payload()); err != nil {
		return err
	}
	if r.Generation != nil {
		return r.Generation.Expected()
	}
	if GenerationRequired(r.Command.Operation()) {
		return cmdRefuse("expected_generation", r.Command.Operation()+" requires expected_generation")
	}
	return nil
}

// Key returns the receipt lookup key and request digest via MutationKey.
func (r MutationRequest) Key() (key, digest string, err error) {
	if commandMissing(r.Command) {
		return "", "", cmdRefuse("command", "request requires a command")
	}
	return MutationKey(r.Principal, r.Session, r.Request, r.Command.Operation(), r.Command.Payload(), r.Revision, r.Generation)
}

// Mutation extends MutationRequest with commit-only inputs excluded from the retry digest.
type Mutation struct {
	MutationRequest
	// History runs a history-control write after Guard and before Command, or nil.
	History HistoryWrite
	// Prepared supplies precomputed commit state for policy commands, compress, and MCP-enabled branches.
	Prepared *PreparedMutation
	// MediaRoot specifies the hosted documents root for delete media retirement (empty uses each deleted session's profile root).
	MediaRoot string
	// Owner supplies the ownership rule for History, import parent linking, and delete footprint traversal.
	Owner *OwnerRule
}

// Mutated is the result of Mutate, indicating whether the response came from a stored retry receipt and any removed sessions.
type Mutated struct {
	Result   map[string]any
	Replayed bool
	Gone     *Gone
}

// Gone describes sessions removed from active lists by a delete or first archive for plugin event dispatch.
type Gone struct {
	Sessions []string
	// Reason is GoneDelete or GoneArchive.
	Reason string
}

// Gone reason constants.
const (
	GoneDelete  = "delete"
	GoneArchive = "archive"
)

// Counters pairs a session's runtime Revision and turn Generation.
type Counters struct {
	Revision   Revision
	Generation Generation
}

// LocalSnapshot captures the local receipt, active target session, and target revision used to prepare a mutation.
type LocalSnapshot struct {
	Receipt        map[string]any
	Target         string
	TargetRevision Revision
}

// Equal reports whether two snapshots have equal Target, TargetRevision, and decoded Receipt values.
func (s LocalSnapshot) Equal(other LocalSnapshot) bool {
	return s.Target == other.Target && s.TargetRevision == other.TargetRevision && jsonx.Equal(s.Receipt, other.Receipt)
}

// PreparedMutation stores precomputed commit state validated against Snapshot for policy, workspace, editor_mcp, compress, and branch mutations.
type PreparedMutation struct {
	Snapshot LocalSnapshot
	Policy   map[string]any
	Git      GitIdentity
	// ToolsChanged indicates whether session tools changed, and MCPServers lists active editor MCP server names.
	ToolsChanged bool
	MCPServers   []string
	InPlace      bool
	Messages     []*sessionsv1.Message
	// Summary is the generated compression summary text, or empty.
	Summary string
	Request string
	Child   string
	// ParentEditorMCP and EditorMCP store serialized editor MCP server selections, or empty.
	ParentEditorMCP string
	EditorMCP       string
	Toolsets        []string
	// SecretRef identifies the stored secret holding copied settings, or empty.
	SecretRef string
}

// GitIdentity stores the git branch and repository root for a workspace directory.
type GitIdentity struct {
	Branch, Root string
}

// HistoryActor represents the authenticated caller performing a history-control write.
type HistoryActor struct {
	Profile, Subject, Login string
	MayCreate               bool
}

// NewHistoryActor constructs a HistoryActor with Login derived via LoginLabel(subject).
func NewHistoryActor(profile, subject string, mayCreate bool) HistoryActor {
	return HistoryActor{Profile: profile, Subject: subject, Login: LoginLabel(subject), MayCreate: mayCreate}
}

// HistoryWrite represents an atomic history-control operation run during Mutate (ClaimHistory or ImportControl).
type HistoryWrite interface {
	historyWrite()
}

// ClaimHistory binds an unreceipted session's history to Actor, failing with permission_denied if unauthorized or missing.
type ClaimHistory struct {
	Actor HistoryActor
}

func (ClaimHistory) historyWrite() {}

// ImportControl binds newly imported sessions to Actor.
type ImportControl struct {
	Actor    HistoryActor
	Sessions []string
}

func (ImportControl) historyWrite() {}

// DeferredStatus marks receipts for deferred picks queued until the next turn boundary (excluded from PolicyPicks).
const DeferredStatus = "deferred"

// DeferredPick stores a model or reasoning pick deferred while a turn is active.
type DeferredPick struct {
	Command   Command
	Principal Principal
	Request   string
	Shown     string
}

// Check validates Principal, Request, and that Command is a valid ModelPick or ReasoningPick.
func (p DeferredPick) Check() error {
	if err := p.Principal.Check(); err != nil {
		return err
	}
	if err := Identity("request_id", p.Request); err != nil {
		return err
	}
	if commandMissing(p.Command) {
		return cmdRefuse("command", "pick requires a command")
	}
	if operation := p.Command.Operation(); operation != OperationModel && operation != OperationReasoning {
		return cmdRefuse("operation", "deferred pick operation must be model or reasoning")
	}
	_, err := ParseMutation(p.Command.Operation(), p.Command.Payload())
	return err
}

// DeferredRequest returns the application request ID for a deferred pick: "deferred-pick:" + request.
func DeferredRequest(request string) string { return "deferred-pick:" + request }

// StoredPick pairs a decoded deferred pick JSON object with its raw stored string for compare-and-swap updates.
type StoredPick struct {
	Pick   map[string]any
	Stored string
}

// PinnedIdentity identifies an exact-retry caller with a reserved retired generation tombstone.
type PinnedIdentity struct {
	Principal Principal
	Request   string
}

// GenerationChain derives deterministic session IDs for numbered generations starting at 0.
type GenerationChain interface {
	// ID returns the derived session ID for generation n.
	ID(n int) string
	generationChain()
}

// APIChain derives generation IDs for an API session via APIGeneration.
type APIChain struct {
	Session string
}

// ID returns APIGeneration(c.Session, n).
func (c APIChain) ID(n int) string { return APIGeneration(c.Session, n) }

func (APIChain) generationChain() {}

// RoomChain derives generation IDs for a hosted room member session via RoomID.
type RoomChain struct {
	Identity [4]string
}

// ID returns RoomID(c.Identity, n).
func (c RoomChain) ID(n int) string { return RoomID(c.Identity, n) }

func (RoomChain) generationChain() {}

// LocalChain derives generation IDs for a local session via LocalID and GenerationRequest.
type LocalChain struct {
	Profile   string
	Principal Principal
	Base      string
}

// ID returns LocalID(c.Profile, c.Principal, GenerationRequest(c.Base, n)).
func (c LocalChain) ID(n int) string {
	return LocalID(c.Profile, c.Principal, GenerationRequest(c.Base, n))
}

func (LocalChain) generationChain() {}

// GenerationRow stores the title, source, and archive flag inspected when selecting an active generation.
type GenerationRow struct {
	Title, Source string
	Archived      bool
}

// GenerationPick is the selected generation number, session ID, and optional existing GenerationRow from FirstGeneration.
type GenerationPick struct {
	Number  int
	Session string
	Row     *GenerationRow
}

// Footprint contains target sessions removed by delete (target first, then sorted) and direct child sessions.
type Footprint struct {
	Targets  []string
	Children []string
}

// StoredClose pairs a session ID with its stored viewer close record.
type StoredClose struct {
	Session, Record string
}

// commandMissing reports whether c is nil or a typed nil pointer implementing Command.
func commandMissing(c Command) bool {
	if c == nil {
		return true
	}
	value := reflect.ValueOf(c)
	return value.Kind() == reflect.Pointer && value.IsNil()
}
