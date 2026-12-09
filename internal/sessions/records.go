package sessions

import (
	"context"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Records reads and writes session records. A write to a session that another live process runs fails with *Elsewhere.
type Records interface {
	// Create makes a session that contains the given messages. A session with a parent sets its relation.
	Create(ctx context.Context, session *sessionsv1.Session, messages ...*sessionsv1.Message) (*sessionsv1.Session, error)
	Get(ctx context.Context, id string) (*sessionsv1.Session, error)
	// Sessions returns the session records for the given ids, whichever process runs each session, each with the first message the user
	// sent as its preview. An id with no session is left out.
	Sessions(ctx context.Context, ids []string) ([]*sessionsv1.Session, error)
	// Resolve returns the profile session that ref identifies: an exact id, a unique id prefix among the profile sessions, or a title. A
	// title resolves to its newest numbered continuation. An empty profile matches a session in any profile, and a title then resolves to
	// the newest session with that title in any profile.
	Resolve(ctx context.Context, profile, ref string) (*sessionsv1.Session, error)
	// Titled finds the profile session by title only and follows it to its newest numbered continuation. An empty profile matches a
	// session in any profile. The BotChat title is the exception: it resolves only to the session that holds it exactly, never to a
	// numbered one, and skips a session archived on purpose, which no longer holds it, while a session only the idle sweep archived
	// still resolves.
	Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error)
	// List returns the sessions that the filter matches, and reports whether more sessions match than the filter limit allows.
	List(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Bare lists sessions like List without reading their previews.
	Bare(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
	// Holding lists the sessions that the filter matches, in List order, that have a non-null value under the key in their model
	// settings. It skips the previews and ignores the filter limit and offset, so the list includes every matching session.
	Holding(ctx context.Context, filter *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error)
	// SubagentsOf lists the subagent sessions that the filter matches for the given parent ids. Each entry is the first session in its
	// subagent conversation. It skips the previews and ignores the filter limit and offset.
	SubagentsOf(ctx context.Context, filter *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error)
	// SetTitle sets the title at the authority level for source and returns the stored title. It returns an empty string when the
	// session already has a title with more authority, and for an automatic title on a bot's hidden Bot Session. A title another session
	// of the profile holds is refused with a *TitleConflict, unless that session gives it up: a compression ancestor of this session, a
	// Bot Session archived on purpose, or an ended session that is shown, not archived and never held a message. A user title for a
	// bot's hidden Bot Session is refused with a *BotChatLocked, and a source other than TitleDerived, TitleLLM and TitleUser as
	// invalid_params for title_source.
	SetTitle(ctx context.Context, id, title, source string) (string, error)
	// NextTitle returns the first unused title for base among the profile sessions: base itself, otherwise base numbered one past the
	// highest number in use.
	NextTitle(ctx context.Context, profile, base string) (string, error)
	// Delete deletes the session conversation and its subagent conversations, and returns every deleted session id.
	Delete(ctx context.Context, id string) ([]string, error)
	Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error)
	Update(ctx context.Context, id string, change Change) error
	// Configure merges values into the session settings key by key, where a nil value drops its key, and sets bare when bare is given.
	// Without fixed, the values go into the choices made for the session. With fixed, they go into the base settings that the session
	// took from its profile and are marked fixed. It returns the stored settings after the merge.
	Configure(ctx context.Context, id string, values map[string]any, bare *bool, fixed bool) (*Overrides, error)
	// Move moves the session, its full conversation and its subagent conversations to another profile. A title that the profile
	// already uses gets a new number.
	Move(ctx context.Context, id, profile string) error
	// Clear deletes every session on the profile and the gateway records for its chats.
	Clear(ctx context.Context, profile string) error
	// Rekey moves the sessions, chat keys and routes for a renamed profile to its new name.
	Rekey(ctx context.Context, old, renamed string) error
	// End ends the conversation at the session for a boundary reason. The session keeps the first reason that ended it.
	End(ctx context.Context, id, reason string) error
	// Reopen removes the boundary where the user left the conversation, when the user returns to it. A compression boundary is never
	// removed.
	Reopen(ctx context.Context, id string) error
	// Branch clones the session. It copies the committed messages into a new session, whichever process runs the original.
	Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error)
}

// TitleDerived, TitleLLM and TitleUser identify who set a title, least authority first. Only a title with the same or more authority
// replaces a title, and a user title always replaces it.
const (
	TitleDerived = "derived"
	TitleLLM     = "llm"
	TitleUser    = "user"
)

// The End constants list why a conversation ended at a session. No other reason ends a session. Whether a session is running depends on
// its owner.
const (
	// The user started a new session in its window
	EndNewSession = "new_session"
	// It continues in a child session that contains its summary
	EndCompression = "compression"
	// A chat app's chat was reset, moved to another session, or started over after sitting idle, at a new day, or once suspended
	EndReset     = "session_reset"
	EndSwitch    = "session_switch"
	EndIdle      = "idle"
	EndDaily     = "daily"
	EndSuspended = "suspended"
	// A chat app session waited longer than the allowed time to continue after a restart
	EndResumeExpired = "resume_pending_expired"
	// It was imported from another agent and arrived already ended
	EndImported = "imported"
	// The room it answered in was disbanded
	EndDisbanded = "room_disbanded"
)

// The Relation constants describe how a session came from its parent.
const (
	// It continues where compression ended its parent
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

// Relations lists the possible session relations, in display order.
var Relations = []string{RelationContinuation, RelationBranch, RelationSubagent, RelationFork, RelationSpawned}

// SourceSubagent is the source for every session in a subagent conversation, including its continuations.
const SourceSubagent = "subagent"

// Surface returns the surface that has the session now, such as tui, acp or a chat app name. When no other surface took the session
// up, it returns the surface that created the session.
func Surface(session *sessionsv1.Session) string {
	if surface := strings.TrimSpace(session.GetSurface()); surface != "" {
		return strings.ToLower(surface)
	}
	return strings.ToLower(strings.TrimSpace(session.GetSource()))
}

// Boundary reports whether a session that ended for reason was left on purpose and its conversation is over, for example a new session
// or a reset chat.
func Boundary(reason string) bool {
	switch reason {
	case EndNewSession, EndReset, EndSwitch, EndIdle, EndDaily, EndSuspended, EndResumeExpired, EndDisbanded:
		return true
	}
	return false
}

// BotChat is the title for the hidden session where a bot answers its messages. The bot finds the session by this title, so the session
// is never renamed and no other title replaces it.
const BotChat = "Bot Session"

// Change lists the changes to a session record. A nil field leaves its value unchanged.
type Change struct {
	// Model and provider for a turn, and their address verbatim from the settings that supplied it, with every ${NAME} kept
	Model, Provider, BaseURL *string
	// Working directory and its git facts
	Directory, GitBranch, GitRoot *string
	// Keys merged into the session model settings, where a nil value removes its key
	ModelConfig map[string]any
	Peer        *sessionsv1.Peer
	Yolo        *bool
	// Surface that has the session now. The surface that made it never changes
	Surface *string
	// Provider account that the session uses
	Account *string
	// Effort and speed requested in the last session step. An empty speed means the usual speed
	Effort, Speed *string
	// Why the last session step ran on a route other than the session settings: fallback, mixture or voice. Empty means the session's
	// own route
	RouteFrom *string
}
