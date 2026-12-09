package sessions

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Gateway keeps the chat records that the chat apps store with sessions, by scope and chat key, and finds the session of a chat by its
// peer. The handoff of a session to a chat app and the failure streaks of the chat cleanup are kept by Store.Coordination.
type Gateway interface {
	// Routes returns the entries in a scope by chat key. Each entry is the JSON that the chat apps keep. An app keeps its chats in the
	// scope with the app name, and keeps other chat records, such as the chat history, in separate scopes.
	Routes(ctx context.Context, scope string) (map[string]string, error)
	SetRoute(ctx context.Context, scope, key, entry string) error
	DeleteRoute(ctx context.Context, scope, key string) error
	// PeerSession returns the newest session for the chat with the peer, or an empty string when the chat has no session.
	PeerSession(ctx context.Context, source string, peer *sessionsv1.Peer) (string, error)
}

// ChatNamespace returns the chat key prefix for a profile, which the stores use to move and remove the profile chats: agent:main: for
// the default profile, and agent:main~: for a profile named main.
func ChatNamespace(profile string) string {
	switch profile {
	case "default":
		return "agent:main:"
	case "main":
		return "agent:main~:"
	}
	return "agent:" + profile + ":"
}

// ChatKey returns the key for a profile chat: its namespace, then the app, the chat kind, the chat and any further parts that separate
// its conversations, such as a thread or a participant. It skips empty parts.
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

// CleanupStalled and CleanupFruitless are the failures that the pre-reply cleanup for a long chat stores with the chat session. These
// failures hold off only that cleanup and never the reply summaries, which have their own limits. CleanupStalled means the summary
// model stayed silent past the cleanup limit, and CleanupFruitless means the cleanup left the chat as long as before.
const (
	CleanupStalled   = "Summarizing this chat before a reply was abandoned because the summary model was silent for too long."
	CleanupFruitless = "Summarizing this chat before a reply did not shorten it."
)

// CleanupOnly reports whether a failure stored with a session holds off only the pre-reply chat cleanup.
func CleanupOnly(failure string) bool {
	return strings.HasPrefix(failure, CleanupStalled) || strings.HasPrefix(failure, CleanupFruitless)
}

// Tallies returns the session data that insights read without reading every message.
type Tallies interface {
	// ToolCalls counts how many times each tool was called, by tool name, in the messages that the user sees in the given sessions, the
	// same messages that Messages reads for Display. Read is how many of those sessions it read.
	ToolCalls(ctx context.Context, ids []string) (calls map[string]int64, read int, err error)
	// Usages returns the usage rows of the given sessions as the store keeps them, one for each model, route and task: those of the
	// session's own turns and of the routes of its turns, which its counters count, and those of its helper tasks, which they leave out.
	Usages(ctx context.Context, ids []string) ([]insights.Row, error)
	// Calls returns the calls to the named tools in the messages that the user sees in the given sessions, and those messages grouped
	// by who wrote them.
	Calls(ctx context.Context, ids, names []string) ([]Called, insights.Roles, error)
}

// Delegations keeps the records of finished background delegations with the session that started them, so they stay listed and reachable
// for as long as that session exists, and go when it is deleted. A record is the agent's own JSON, read only when someone asks for it.
type Delegations interface {
	// KeepDelegation stores the finished delegation's record, replacing one stored under its id. It returns ErrNotFound when the session
	// that started the delegation was deleted.
	KeepDelegation(ctx context.Context, kept KeptDelegation) error
	// KeptDelegations returns the records stored for the conversations that the sessions with the given ids are in, oldest first, so a
	// record is found from every session that continued the session that started it. It returns only the records from the extension or
	// other starter that By identifies when By is set, and only the records with a failed task when Failed is set.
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
