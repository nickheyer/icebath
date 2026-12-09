package sessions

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RouteSessionField is the member of a routing entry that names the session its chat routes to. The store reads no other member of an
// entry: a delete drops every route whose entry names a deleted session by it, and a route save skips an entry that names a retired
// session. An entry names a session only when the member is a JSON string.
const RouteSessionField = "session_id"

// EndSupersededByRepair is the end reason of a keyed session whose chat identity an orphan repair gave to the unkeyed session that
// continued it. The chat goes on in that session, so recovery never resumes the ended one.
const EndSupersededByRepair = "superseded_by_repair"

// ChatAdoptedKey is the model settings key, holding true, that marks a subagent session a person switched a chat onto. The chat owns
// that session from then on, so the recovery of the chat's peer takes it, where every other subagent session is left out.
const ChatAdoptedKey = "_chat_adopted"

// OrphanGap is the default contiguity window of orphan repair: a keyed session of the same chat app that fell quiet within this time of
// an unkeyed session's start is the one it continued.
const OrphanGap = 900 * time.Second

// EvidenceLineage and EvidenceContiguity name what tied an orphan to its donor: the parent of the orphan, or the one keyed session that
// fell quiet within the window of the orphan's start.
const (
	EvidenceLineage    = "lineage"
	EvidenceContiguity = "contiguity"
)

// TopicAuto and TopicRestored are the modes of a topic binding: a topic the bot made for a new session, and a topic a person bound to an
// earlier session.
const (
	TopicAuto     = "auto"
	TopicRestored = "restored"
)

// TopicProfile returns the profile a topic row is kept under: the name without surrounding space, and default for an empty one.
func TopicProfile(name string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	return "default"
}

// Routing keeps the routing index of the chat apps beside the single routes that Gateway reads and writes: the whole-scope save, the
// retirement check that every route save runs, the entry that names a session, and the sweep of the routes that name sessions. A route
// is retired when the session its entry names carries a live retirement marker, which a delete writes in the transaction that removes the
// session and drops every route that names it. It also keeps the chat peers of sessions, the repair of sessions that lost their chat
// identity, and the topic tables of the chat apps.
type Routing interface {
	Peers
	OrphanRepair
	TopicTables
	// ReplaceRoutes replaces every route of the scope with the entries, chat key to entry, in one write, and leaves other scopes alone. A
	// pair with an empty key or entry is dropped. An entry that names a retired session is not saved and its key leaves the scope, and
	// the sorted keys of those entries are returned, so a copy of the index kept elsewhere leaves them out too. Only the difference is
	// written: a route whose entry is unchanged keeps its row and its time. No entries deletes the scope. An entry that is not JSON is
	// refused as invalid_params and nothing is written.
	ReplaceRoutes(ctx context.Context, scope string, entries map[string]string) ([]string, error)
	// RouteRetired reports whether a route save skips the entry, because the session it names carries a live retirement marker. An entry
	// that names no session is never retired, and an entry that is not JSON is refused as invalid_params.
	RouteRetired(ctx context.Context, entry string) (bool, error)
	// RouteFor returns the parsed entry, in any scope, that names the session, or nil when no entry names it. When several entries name
	// it, the one written last wins. Each call returns a fresh copy, so a change to it changes nothing stored.
	RouteFor(ctx context.Context, session string) (map[string]any, error)
	// SweepRoutes deletes every route, in any scope, whose entry names one of the sessions, in one write, and returns how many it
	// deleted. It writes nothing when no route names them, and a route that a save pointed at another session meanwhile stays.
	SweepRoutes(ctx context.Context, ids []string) (int, error)
}

// Peers stamps the chat peer of a session and finds the session of a chat peer and of a chat.
type Peers interface {
	// StampPeer stamps the chat peer on the session: the surface and the user, session key, chat, chat kind and thread of peer replace
	// the stored ones, an empty one stored as none, and the display name and origin of peer and the transport profile of stamp replace
	// the stored ones only when they are set. An empty id or session key writes nothing. A session the store does not have is inserted
	// with that identity in stamp.Profile, started now, with no retirement check. With stamp.Ancestors the stamp lands on the session
	// and on every compression ancestor and nothing is inserted, and with stamp.Messaging too, every local conversation whose receipt
	// names one of the stamped sessions is handed to the chat app in the same write.
	StampPeer(ctx context.Context, id, surface string, peer *sessionsv1.Peer, stamp PeerStamp) error
	// LatestPeer returns the latest session of the profile that the chat peer can take up again, or nil, in one read. A candidate is open
	// or owned by a completed handoff, is no subagent session the chat does not own, and has no session of the same peer that ended at a
	// reset after the candidate's last activity. The session key of peer is matched first, sessions with messages first and then the
	// most recent. Only when it finds none and peer names both a chat and a chat kind, the surface, user, chat, chat kind and thread are
	// matched as text, among sessions with messages, the most recent first. A peer without a session key finds nothing.
	LatestPeer(ctx context.Context, profile, surface string, peer *sessionsv1.Peer) (*RecoveredPeer, error)
	// SessionForOrigin returns the newest open keyed session of the profile whose surface equals platform under ASCII case folding and
	// whose chat equals chat, with a thread its thread too, or an empty id. With a user, the newest session of that user wins, and
	// several sessions of none of them read empty. Without one, sessions of more than one user read empty. An empty platform or chat
	// reads empty.
	SessionForOrigin(ctx context.Context, profile, platform, chat string, thread, user *string) (string, error)
}

// PeerStamp tells StampPeer how far a stamp reaches and what a missing session is made with.
type PeerStamp struct {
	// Profile is the profile of a session the stamp inserts
	Profile string
	// TransportProfile replaces the stored transport profile when it is set
	TransportProfile string
	// Ancestors stamps every compression ancestor of the session too, and inserts no missing session
	Ancestors bool
	// Messaging hands the local conversations of the stamped sessions to the chat app. It is read only with Ancestors
	Messaging bool
}

// RecoveredPeer is the session LatestPeer picked, and whether it holds messages: a message count above zero or a stored message.
type RecoveredPeer struct {
	Session  *sessionsv1.Session
	Messages bool
}

// OrphanRepair finds the sessions of chat apps that lost their chat identity and gives each the identity of the keyed session it
// continued, and prunes keyed sessions that never ran a turn.
type OrphanRepair interface {
	// Orphans returns every session of the profile, or of every profile for an empty one, that holds messages and has no session key and
	// is no branch, subagent session, fork or spawned task, nor a continuation of a subagent session, a fork or a spawned task, oldest
	// started first, in one read. A session a local reset made, and its continuations, count. A session with a parent names that parent
	// as its donor when the parent is keyed with the same surface. Any other session names the one keyed session of the same surface whose user is
	// compatible, either empty or equal, and whose last activity lies within gap of the orphan's start and before the orphan's last
	// activity. A donor is always of the orphan's profile, and sessions that name one donor are all left unadoptable. The window is gap as
	// given: a gap of zero admits only a donor that fell quiet at the orphan's start, a negative gap admits none, and a caller without a
	// window of its own passes OrphanGap. Nothing is written.
	Orphans(ctx context.Context, profile string, gap time.Duration) ([]Orphan, error)
	// AdoptOrphan gives the orphan the chat identity of the donor and ends the donor with EndSupersededByRepair, in one write that reads
	// both again. It reports false and writes nothing when an id is empty, the ids are equal, a session is missing, the donor is unkeyed,
	// the orphan is keyed, the surfaces differ, or either is outside the profile. The orphan takes the donor's session key and fills its
	// empty chat, chat kind, thread, user, origin, display name and parent from the donor, the donor itself being the parent.
	// A donor that ended already keeps its end time, and also its end reason when a summary or a reset ended it, because the compression
	// chain and the lineage of a local conversation are read by those reasons. Any other end reason of the donor becomes
	// EndSupersededByRepair.
	AdoptOrphan(ctx context.Context, profile, orphan, donor string) (bool, error)
	// NeverActive returns the keyed open sessions of the profile, or of every profile for an empty one, started more than olderThan ago
	// that never ran a turn: no title, no activity, no message, tool call, model call or token counted, no stored message, not pinned and
	// not archived, oldest started first. A negative age is refused as invalid_params, because it would match every such session.
	NeverActive(ctx context.Context, profile string, olderThan time.Duration) ([]NeverActive, error)
	// PruneNeverActive deletes the sessions NeverActive returns for the profile, leaving out a session that is not its whole conversation,
	// such as a segment of a longer local conversation, a step of a compression chain or a session of a local conversation whose receipt
	// does not validate, and every session that a live turn or summary, another live process or live input holds, itself or a subagent
	// session its delete takes along, which counts as skipped. The write checks each session again: one that is no longer never active
	// stays and counts nowhere, and one another writer deleted since is listed in Deleted with its routes counted, and not counted in
	// Sessions. The routes that named a deleted session are counted before the delete, which drops them, and a sweep after the commit
	// takes the routes a save brought back.
	PruneNeverActive(ctx context.Context, profile string, olderThan time.Duration) (NeverActivePrune, error)
}

// Orphan is a session with messages and no session key, and the donor it can take its chat identity from. Evidence is EvidenceLineage,
// EvidenceContiguity or empty when no donor was named, and Reason tells why a session is not adoptable.
type Orphan struct {
	ID, Surface     string
	Messages        int
	Started, Active time.Time
	Donor, Key      string
	Evidence        string
	Adoptable       bool
	Reason          string
}

// NeverActive is a keyed open session that never ran a turn, with its chat peer.
type NeverActive struct {
	ID, Key, Surface     string
	Chat, ChatType, User string
	Started              time.Time
}

// NeverActivePrune is what PruneNeverActive did: the sessions it deleted, the routes that named them, and the sessions it kept because a
// live turn or summary held them. Deleted lists the sorted candidates it did not keep, and Removed the sorted ids of every session the
// delete removed, the subagent sessions it reached included.
type NeverActivePrune struct {
	Sessions, Routes, Skipped int
	Deleted, Removed          []string
}

// TopicTables gives the topic tables a chat app keeps in the store, by the app's name.
type TopicTables interface {
	// Topics returns the topic store of the chat app, and false when the store keeps no topic tables for it.
	Topics(platform string) (TopicStore, bool)
}

// TopicStore keeps the chats of a chat app that run one topic for each session, and the session each of their topics is bound to. Rows
// are kept by profile, the profile read through TopicProfile, so bots of two profiles that share a chat id keep apart. A deleted session
// loses its binding with its row.
type TopicStore interface {
	// EnableTopics turns topics on for the chat in one write: the user is the one who turned them on, the capability flags are stored as
	// given, nil as unchecked, and the first time topics were turned on is kept.
	EnableTopics(ctx context.Context, profile, chat, user string, topics, userTopics *bool) error
	// DisableTopics turns topics off for the chat and, with clear, deletes the chat's bindings in the profile, in one write.
	DisableTopics(ctx context.Context, profile, chat string, clear bool) error
	// DeleteTopic deletes the binding of the topic and returns how many bindings it deleted. Deleting the chat's last binding in the
	// profile turns topics off for the chat in the same write.
	DeleteTopic(ctx context.Context, profile, chat, thread string) (int, error)
	// BindTopic binds the topic to the session in one write and reports whether it did. A session bound to another topic is refused with
	// *TopicLinked, unless the bind moves the session and that binding is in the same profile, which then goes in the same write. Binding
	// the same topic again keeps its first link time, and binding it to another session replaces that session's binding. A session the
	// store does not have is refused as not found. With an expected session, the bind goes through only while the topic's binding names
	// that session, and reports false with nothing written otherwise.
	BindTopic(ctx context.Context, bind TopicBind) (bool, error)
	// TopicsOn reports whether the user turned topics on for the chat and they are still on.
	TopicsOn(ctx context.Context, profile, chat, user string) (bool, error)
	// Topic returns the binding of the topic, or nil.
	Topic(ctx context.Context, profile, chat, thread string) (*TopicBinding, error)
	// ChatTopics returns the chat's bindings in the profile, the most recently bound first.
	ChatTopics(ctx context.Context, profile, chat string) ([]TopicBinding, error)
	// SessionTopic returns the binding of the session in any profile, or nil.
	SessionTopic(ctx context.Context, session string) (*TopicBinding, error)
}

// TopicBinding is a topic of a chat bound to one session. Mode is TopicAuto or TopicRestored, Linked is when the topic was first bound
// and Updated when it was bound last.
type TopicBinding struct {
	Profile, Chat, Thread, User string
	Key, Session, Mode          string
	Linked, Updated             time.Time
}

// TopicBind asks BindTopic to bind a topic of a chat to a session. Mode is TopicAuto when it is empty. Expected makes the bind go through
// only while the topic is bound to that session, and Move lets a session bound to another topic of the profile move here.
type TopicBind struct {
	Profile, Chat, Thread, User string
	Key, Session, Mode          string
	Expected                    string
	Move                        bool
}

// TopicLinked refuses a topic bind of a session that another topic already holds. Nothing was written. errors.Is matches it against
// fault.ErrConflict and the kinds above it.
type TopicLinked struct {
	Session string
}

func (e *TopicLinked) Error() string {
	return "This session is already linked to another topic, so it was not linked here. Unlink it there first."
}

// Is reports whether target is fault.ErrConflict or a kind above it.
func (e *TopicLinked) Is(target error) bool { return fault.ErrConflict.Is(target) }

// Cause returns the unknown bucket, because a session held by another topic is not a storage failure.
func (e *TopicLinked) Cause() fault.Cause { return fault.CauseUnknown }

// Unwrap returns the refusal as a connect error with the already exists code.
func (e *TopicLinked) Unwrap() error {
	return connect.NewError(connect.CodeAlreadyExists, e.Error())
}
