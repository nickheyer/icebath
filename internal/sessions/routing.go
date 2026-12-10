package sessions

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RouteSessionField is the JSON field in a routing entry that identifies the target session ID.
const RouteSessionField = "session_id"

// EndSupersededByRepair is the end reason assigned to a keyed donor session after its chat identity was transferred to an unkeyed continuation.
const EndSupersededByRepair = "superseded_by_repair"

// ChatAdoptedKey is the model_config flag marking a subagent session adopted by a chat, allowing peer recovery to select it.
const ChatAdoptedKey = "_chat_adopted"

// OrphanGap is the default contiguity window for matching an unkeyed orphan session to a recently active keyed donor session.
const OrphanGap = 900 * time.Second

// Orphan matching evidence values: direct parent lineage or time-window contiguity.
const (
	EvidenceLineage    = "lineage"
	EvidenceContiguity = "contiguity"
)

// Topic binding modes: automatically created for a new session or manually bound to an existing session.
const (
	TopicAuto     = "auto"
	TopicRestored = "restored"
)

// TopicProfile returns the trimmed profile name, defaulting to "default" when empty.
func TopicProfile(name string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	return "default"
}

// Routing manages chat app routing indexes, session retirement checks, chat peers, orphan repair, and topic bindings.
type Routing interface {
	Peers
	OrphanRepair
	TopicTables
	// ReplaceRoutes atomically replaces all routes in scope with entries (dropping empty keys/values and entries referencing retired
	// sessions), returning sorted skipped keys. Deletes scope if entries is empty, and rejects invalid JSON with invalid_params.
	ReplaceRoutes(ctx context.Context, scope string, entries map[string]string) ([]string, error)
	// RouteRetired reports whether entry references a session with an active retirement marker. Rejects invalid JSON with invalid_params.
	RouteRetired(ctx context.Context, entry string) (bool, error)
	// RouteFor returns a fresh copy of the most recently written route entry referencing session across any scope, or nil if none exists.
	RouteFor(ctx context.Context, session string) (map[string]any, error)
	// SweepRoutes atomically deletes all routes across any scope referencing any session in ids and returns the deleted count.
	SweepRoutes(ctx context.Context, ids []string) (int, error)
}

// Peers records and resolves chat peer identities for sessions.
type Peers interface {
	// StampPeer records surface and peer metadata on id, creating a missing session under stamp.Profile unless stamp.Ancestors is true
	// (which stamps all compression ancestors without inserting). With stamp.Messaging, also transfers local receipts to the chat app.
	StampPeer(ctx context.Context, id, surface string, peer *sessionsv1.Peer, stamp PeerStamp) error
	// LatestPeer returns the most recent recoverable session in profile matching peer's session key (falling back to surface, user,
	// chat, chat kind, and thread if messages exist), excluding sessions superseded by a newer reset.
	LatestPeer(ctx context.Context, profile, surface string, peer *sessionsv1.Peer) (*RecoveredPeer, error)
	// SessionForOrigin returns the newest open keyed session ID in profile matching platform, chat, optional thread, and optional user.
	SessionForOrigin(ctx context.Context, profile, platform, chat string, thread, user *string) (string, error)
}

// PeerStamp configures StampPeer behavior.
type PeerStamp struct {
	// Profile is assigned when inserting a missing session.
	Profile string
	// TransportProfile overrides the stored transport profile when non-empty.
	TransportProfile string
	// Ancestors applies the stamp across all compression ancestors without inserting a missing session.
	Ancestors bool
	// Messaging transfers local receipts of stamped sessions to the chat app (effective only with Ancestors).
	Messaging bool
}

// RecoveredPeer pairs a recovered session from LatestPeer and a flag indicating whether it contains messages.
type RecoveredPeer struct {
	Session  *sessionsv1.Session
	Messages bool
}

// OrphanRepair detects unkeyed chat sessions that lost their routing identity, transfers donor identities, and prunes empty keyed sessions.
type OrphanRepair interface {
	// Orphans lists unkeyed non-forked sessions with messages in profile (or all profiles if empty) and their candidate keyed donor
	// sessions matched by parent lineage or contiguity within gap.
	Orphans(ctx context.Context, profile string, gap time.Duration) ([]Orphan, error)
	// AdoptOrphan transfers donor's chat identity to orphan and ends donor with EndSupersededByRepair (preserving existing compression
	// or reset end reasons) in a single write. Returns false if validation fails.
	AdoptOrphan(ctx context.Context, profile, orphan, donor string) (bool, error)
	// NeverActive lists keyed open sessions in profile (or all profiles if empty) older than olderThan that have no title, activity,
	// messages, counts, pin, or archive flag. Rejects negative durations with invalid_params.
	NeverActive(ctx context.Context, profile string, olderThan time.Duration) ([]NeverActive, error)
	// PruneNeverActive deletes standalone never-active sessions in profile older than olderThan, skipping owned/active sessions and
	// sweeping routes pointing to deleted sessions.
	PruneNeverActive(ctx context.Context, profile string, olderThan time.Duration) (NeverActivePrune, error)
}

// Orphan describes an unkeyed session with messages, its candidate donor, matching evidence, and adoptability status.
type Orphan struct {
	ID, Surface     string
	Messages        int
	Started, Active time.Time
	Donor, Key      string
	Evidence        string
	Adoptable       bool
	Reason          string
}

// NeverActive describes an open keyed session that never ran a turn.
type NeverActive struct {
	ID, Key, Surface     string
	Chat, ChatType, User string
	Started              time.Time
}

// NeverActivePrune summarizes the sessions and routes removed and skipped by PruneNeverActive.
type NeverActivePrune struct {
	Sessions, Routes, Skipped int
	Deleted, Removed          []string
}

// TopicTables provides per-platform topic binding stores.
type TopicTables interface {
	// Topics returns the TopicStore for platform, or false if topics are unsupported for it.
	Topics(platform string) (TopicStore, bool)
}

// TopicStore manages per-topic session bindings for a chat platform, scoped by TopicProfile.
type TopicStore interface {
	// EnableTopics enables topics for chat in profile while preserving the initial enable timestamp.
	EnableTopics(ctx context.Context, profile, chat, user string, topics, userTopics *bool) error
	// DisableTopics disables topics for chat in profile and optionally deletes its bindings when clear is true.
	DisableTopics(ctx context.Context, profile, chat string, clear bool) error
	// DeleteTopic removes a topic binding and disables topics for chat if it was the last remaining binding in profile.
	DeleteTopic(ctx context.Context, profile, chat, thread string) (int, error)
	// BindTopic binds a topic to a session atomically, failing with *TopicLinked if the session is bound elsewhere (unless Move is true
	// within the same profile) or not found if the session is missing.
	BindTopic(ctx context.Context, bind TopicBind) (bool, error)
	// TopicsOn reports whether topics are currently enabled for chat in profile.
	TopicsOn(ctx context.Context, profile, chat, user string) (bool, error)
	// Topic returns the binding for thread in chat and profile, or nil if unbound.
	Topic(ctx context.Context, profile, chat, thread string) (*TopicBinding, error)
	// ChatTopics returns all bindings for chat in profile, ordered most recently bound first.
	ChatTopics(ctx context.Context, profile, chat string) ([]TopicBinding, error)
	// SessionTopic returns the binding for session across any profile, or nil if unbound.
	SessionTopic(ctx context.Context, session string) (*TopicBinding, error)
}

// TopicBinding represents a chat topic bound to a session.
type TopicBinding struct {
	Profile, Chat, Thread, User string
	Key, Session, Mode          string
	Linked, Updated             time.Time
}

// TopicBind specifies parameters for BindTopic. Mode defaults to TopicAuto. Expected enforces optimistic concurrency, and Move reassigns a
// session already bound in the same profile.
type TopicBind struct {
	Profile, Chat, Thread, User string
	Key, Session, Mode          string
	Expected                    string
	Move                        bool
}

// TopicLinked is returned when BindTopic attempts to bind a session already linked to another topic. It matches fault.ErrConflict.
type TopicLinked struct {
	Session string
}

func (e *TopicLinked) Error() string {
	return "This session is already linked to another topic. Unlink it there first."
}

// Is reports whether target is fault.ErrConflict or a parent kind.
func (e *TopicLinked) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns fault.CauseUnknown.
func (e *TopicLinked) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns a Connect already-exists error.
func (e *TopicLinked) Unwrap() error {
	return connect.NewError(connect.CodeAlreadyExists, e.Error())
}
