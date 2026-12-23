package sessions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Records reads and writes session metadata. Writes to a session owned by another live process fail with *Elsewhere.
type Records interface {
	// Create creates a session with optional initial messages, recording its parent relation if a parent is set.
	Create(ctx context.Context, session *sessionsv1.Session, messages ...*sessionsv1.Message) (*sessionsv1.Session, error)
	Get(ctx context.Context, id string) (*sessionsv1.Session, error)
	// Sessions returns session records for ids regardless of owning process, with each session's first user message as its preview.
	// Missing IDs are omitted.
	Sessions(ctx context.Context, ids []string) ([]*sessionsv1.Session, error)
	// Resolve finds a session in profile (or any profile if empty) by exact ID, unique ID prefix, or title (resolving to its newest
	// numbered continuation).
	Resolve(ctx context.Context, profile, ref string) (*sessionsv1.Session, error)
	// Titled finds a session in profile (or any profile if empty) by title and follows it to its newest numbered continuation.
	// BotChat resolves only to the exact session title, skipping explicitly archived sessions.
	Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error)
	// List returns sessions matching filter and reports whether more matches exist beyond filter's limit.
	List(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Bare lists sessions like List without loading message previews.
	Bare(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Holding returns all sessions matching filter (ignoring limit and offset) that have a non-null model_config entry for key.
	Holding(ctx context.Context, filter *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error)
	// SubagentsOf returns the root session for each subagent conversation matching filter under parents, without previews or limits.
	SubagentsOf(ctx context.Context, filter *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error)
	// SetTitle sets the session title if source has sufficient authority (TitleDerived < TitleLLM < TitleUser) and returns the stored
	// title. Rejects duplicates with *TitleConflict (unless held by a compression ancestor, explicitly archived Bot Session, or empty
	// ended session), user renames on Bot Session with *BotChatLocked, and invalid sources with invalid_params.
	SetTitle(ctx context.Context, id, title, source string) (string, error)
	// NextTitle returns the first unused title for base in profile (base itself, or base with the next available #N suffix).
	NextTitle(ctx context.Context, profile, base string) (string, error)
	// Delete deletes the session's conversation and all subagent conversations, returning all deleted session IDs.
	Delete(ctx context.Context, id string) ([]string, error)
	Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error)
	Update(ctx context.Context, id string, change Change) error
	// Configure merges values into session overrides (nil deletes keys) and optionally sets bare; with fixed=true, updates the fixed
	// profile baseline instead. Returns the resulting overrides.
	Configure(ctx context.Context, id string, values map[string]any, bare *bool, fixed bool) (*Overrides, error)
	// Move moves the session, its conversation, and its subagent conversations to profile, renumbering colliding titles.
	Move(ctx context.Context, id, profile string) error
	// Clear deletes all sessions and gateway chat records for profile.
	Clear(ctx context.Context, profile string) error
	// Rekey updates sessions, chat keys, and routes when a profile is renamed from old to renamed.
	Rekey(ctx context.Context, old, renamed string) error
	// Movable reports why Rekey would refuse that rename right now, or nil, and changes nothing. It is asked before the profile's
	// folder is renamed, since a refusal after it would leave the records under a name that no longer exists.
	Movable(ctx context.Context, old, renamed string) error
	// End marks the session ended with reason, preserving the first end reason recorded.
	End(ctx context.Context, id, reason string) error
	// Reopen clears a user-initiated boundary end reason when resuming a conversation; compression boundaries are never cleared.
	Reopen(ctx context.Context, id string) error
	// Branch clones a session by copying its committed messages into a new session regardless of owning process.
	Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error)
}

// Title authority levels ordered from lowest to highest; a title can be replaced only by the same or higher authority.
const (
	TitleDerived = "derived"
	TitleLLM     = "llm"
	TitleUser    = "user"
)

// Session end reason constants.
const (
	// EndNewSession indicates the user started a new session in the window.
	EndNewSession = "new_session"
	// EndCompression indicates the session continued into a summary child session.
	EndCompression = "compression"
	// EndReset, EndSwitch, EndIdle, EndDaily, and EndSuspended indicate chat platform lifecycle transitions.
	EndReset     = "session_reset"
	EndSwitch    = "session_switch"
	EndIdle      = "idle"
	EndDaily     = "daily"
	EndSuspended = "suspended"
	// EndResumeExpired indicates a chat session exceeded the post-restart resume timeout.
	EndResumeExpired = "resume_pending_expired"
	// EndImported indicates a session imported from another agent already in an ended state.
	EndImported = "imported"
	// EndDisbanded indicates the room hosting the session was disbanded.
	EndDisbanded = "room_disbanded"
)

// Session parent relation constants.
const (
	// RelationContinuation indicates a compression continuation child session.
	RelationContinuation = "continuation"
	// RelationBranch indicates a user-cloned branch session.
	RelationBranch = "branch"
	// RelationSubagent indicates a subagent task session spawned by its parent.
	RelationSubagent = "subagent"
	// RelationFork indicates a session forked from a copy of its parent's messages.
	RelationFork = "fork"
	// RelationSpawned indicates a background session started without copying its parent's messages.
	RelationSpawned = "spawned"
)

// Relations lists all session parent relation values in display order.
var Relations = []string{RelationContinuation, RelationBranch, RelationSubagent, RelationFork, RelationSpawned}

// SourceSubagent is the source value for all sessions in a subagent conversation, including continuations.
const SourceSubagent = "subagent"

// SourceKanban is the source value of a kanban worker's sessions, which the board's dispatcher runs and supervises.
const SourceKanban = "kanban"

// KanbanOwned reports whether resuming id would continue a kanban worker's transcript: id, the session a resume of it loads, or any
// compression segment that resume reads has the kanban source. Only the board's dispatcher may continue such a transcript, because a
// client writing to it would be a second writer in the task's workspace that the board can neither see nor supervise.
func KanbanOwned(ctx context.Context, store Store, id string) (bool, error) {
	target, err := store.ResumeTarget(ctx, id)
	if err != nil {
		return false, err
	}
	lineage, err := store.ResumeLineage(ctx, cmp.Or(target, id))
	if err != nil {
		return false, err
	}
	seen := map[string]bool{}
	for _, segment := range append([]string{id, target}, lineage...) {
		if segment == "" || seen[segment] {
			continue
		}
		seen[segment] = true
		session, err := store.Get(ctx, segment)
		switch {
		case errors.Is(err, ErrNotFound):
			continue
		case err != nil:
			return false, err
		case session.GetSource() == SourceKanban:
			return true, nil
		}
	}
	return false, nil
}

// KanbanRefusal is the refusal for a client write to a kanban worker's transcript.
func KanbanRefusal(id string) error {
	return fmt.Errorf("Session %s is a kanban worker's transcript. Continuing it here would make a writer the kanban board cannot see or "+
		"supervise, so retry or unblock its card on the board instead.", id)
}

// Surface returns the current surface for session (falling back to the creation source if surface is unset), lowercased and trimmed.
func Surface(session *sessionsv1.Session) string {
	if surface := strings.TrimSpace(session.GetSurface()); surface != "" {
		return strings.ToLower(surface)
	}
	return strings.ToLower(strings.TrimSpace(session.GetSource()))
}

// Boundary reports whether reason represents an explicit conversation boundary (such as a new session or reset).
func Boundary(reason string) bool {
	switch reason {
	case EndNewSession, EndReset, EndSwitch, EndIdle, EndDaily, EndSuspended, EndResumeExpired, EndDisbanded:
		return true
	}
	return false
}

// BotChat is the reserved title for a bot's hidden session; it cannot be renamed or overwritten.
const BotChat = "Bot Session"

// Change specifies partial updates to a session record; nil fields are left unchanged.
type Change struct {
	// Model, Provider, and BaseURL update the active turn route (BaseURL preserves unexpanded ${NAME} references).
	Model, Provider, BaseURL *string
	// Working directory and Git metadata.
	Directory, GitBranch, GitRoot *string
	// ModelConfig merges keys into session model_config (nil values delete keys).
	ModelConfig map[string]any
	Peer        *sessionsv1.Peer
	// ApprovalMode sets the session's own approval mode: manual, smart, off, or empty to follow the profile's mode.
	ApprovalMode *string
	// Surface updates the current surface while preserving the creation source.
	Surface *string
	// Account sets the provider account used by the session.
	Account *string
	// Effort and Speed update the requested reasoning effort and speed (empty Speed resets to default).
	Effort, Speed *string
	// RouteFrom records why the last step used a non-default route ("fallback", "mixture", "voice", or empty).
	RouteFrom *string
}
