package sessions

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Gateway stores chat platform routing entries by scope and chat key and resolves sessions by peer.
type Gateway interface {
	// Routes returns all JSON routing entries in scope keyed by chat key.
	Routes(ctx context.Context, scope string) (map[string]string, error)
	SetRoute(ctx context.Context, scope, key, entry string) error
	DeleteRoute(ctx context.Context, scope, key string) error
	// PeerSession returns the newest session ID matching source and peer, or "" if none exists.
	PeerSession(ctx context.Context, source string, peer *sessionsv1.Peer) (string, error)
}

// ChatNamespace returns the chat key prefix for profile ("agent:main:" for "default", "agent:main~:" for "main", or "agent:<profile>:").
func ChatNamespace(profile string) string {
	switch profile {
	case "default":
		return "agent:main:"
	case "main":
		return "agent:main~:"
	}
	return "agent:" + profile + ":"
}

// ChatKey builds a colon-joined chat key starting with ChatNamespace(profile), omitting empty parts.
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

// CleanupStalled and CleanupFruitless are pre-reply cleanup failure messages that defer future pre-reply cleanup without blocking reply summarization.
const (
	CleanupStalled   = "Summarizing this chat before a reply was abandoned because the summary model was silent for too long."
	CleanupFruitless = "Summarizing this chat before a reply did not shorten it."
)

// CleanupOnly reports whether failure indicates only a pre-reply cleanup failure.
func CleanupOnly(failure string) bool {
	return strings.HasPrefix(failure, CleanupStalled) || strings.HasPrefix(failure, CleanupFruitless)
}

// Tallies provides fast aggregate queries over session messages and usage rows for insights.
type Tallies interface {
	// ToolCalls counts visible tool calls by tool name across ids, returning the count map and number of sessions read.
	ToolCalls(ctx context.Context, ids []string) (calls map[string]int64, read int, err error)
	// Usages returns stored usage attribution rows for ids across main turns and helper tasks.
	Usages(ctx context.Context, ids []string) ([]insights.Row, error)
	// Calls returns visible calls to the named tools and visible message counts by author role.
	Calls(ctx context.Context, ids, names []string) ([]Called, insights.Roles, error)
}

// Delegations persists completed background delegation records attached to their originating session.
type Delegations interface {
	// KeepDelegation stores or replaces a completed delegation record, returning ErrNotFound if the originating session was deleted.
	KeepDelegation(ctx context.Context, kept KeptDelegation) error
	// KeptDelegations returns stored delegation payloads (oldest first) for conversations containing the given session IDs, filtered by By and Failed.
	KeptDelegations(ctx context.Context, filter DelegationFilter) ([][]byte, error)
}

// KeptDelegation represents a completed background delegation record stored in the database.
type KeptDelegation struct {
	ID, Session, By string
	Completed       time.Time
	Failed          bool
	Record          []byte
}

// DelegationFilter filters kept delegation records by session IDs, starter (By), and failure status.
type DelegationFilter struct {
	Sessions []string
	By       string
	Failed   bool
}

// IdleRoute is a chat routing row last written before an idle cutoff.
type IdleRoute struct {
	Scope, Key, Entry string
	Updated           time.Time
	// Stamp keeps the stored write time exactly, so DropIdleRoute only drops a row nobody wrote since it was listed.
	Stamp float64
}

// RouteAging is the optional store capability that finds and drops chat routes nobody wrote for a long time. Only the key-to-session
// mapping goes; the conversation stays, and a message on that chat starts or finds its session again.
type RouteAging interface {
	// IdleRoutes lists routing rows last written before cutoff, oldest first, up to limit.
	IdleRoutes(ctx context.Context, cutoff time.Time, limit int) ([]IdleRoute, error)
	// DropIdleRoute deletes route when it was not written since it was listed, reporting whether it did.
	DropIdleRoute(ctx context.Context, route IdleRoute) (bool, error)
}
