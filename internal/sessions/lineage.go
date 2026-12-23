package sessions

import (
	"context"
	"time"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Lineage traverses session parent trees and manages durable compression counters. A continuation is a child with RelationContinuation
// created by Continue when ending a parent for compression. Operations on an unknown session ID treat it as an isolated single-session node.
type Lineage interface {
	// ReopenOrphan clears the compression-ended state of an orphaned session (one with no continuation and no live summary lock) in a
	// single write so it can accept messages again. Any matching expired summary lock is deleted in the same write. Returns true if
	// reopened.
	ReopenOrphan(ctx context.Context, id string) (bool, error)
	// Chain lists the compression chain forward from id to its tip (inclusive), bounded by ChainLimit and cycle-safe. At each step it
	// prefers a re-compressed continuation, then an unended one, then most recently active, latest started, and greatest ID.
	Chain(ctx context.Context, id string) ([]string, error)
	// Root returns the root ancestor of id across all parent relations, or id itself if it has no parent or is not in the store.
	Root(ctx context.Context, id string) (string, error)
	// ResumeTarget resolves the session to load on resume: the compression chain tip, followed downward through continuations with
	// messages (preferring latest started). Returns the best ID resolved alongside any error.
	ResumeTarget(ctx context.Context, id string) (string, error)
	// ResumeLineage lists the sessions read by a display resume of id in chronological order, or just id if any step is not a
	// compression continuation.
	ResumeLineage(ctx context.Context, id string) ([]string, error)
	// Delegates lists subagent session IDs belonging to id in arbitrary order, walking up through parents (stopping before a subagent
	// and after a branch) and recursively collecting their subagent compression chains.
	Delegates(ctx context.Context, id string) ([]string, error)
	// TranscriptLineage lists the sessions read for a subagent transcript in chronological order (its ResumeLineage, or just id if not
	// a subagent).
	TranscriptLineage(ctx context.Context, id string) ([]string, error)
	// Segments maps each known ID in ids to its current conversation segment (local receipt target, compression chain tip if
	// compression-ended, or the ID itself).
	Segments(ctx context.Context, ids []string) (map[string]string, error)
	// AncestorPrefix returns display messages from sessions preceding id in its resume lineage (without row IDs), deduplicated by
	// message_uid using the smallest slot and newest candidate row.
	AncestorPrefix(ctx context.Context, id string) ([]*sessionsv1.Message, error)
	// Counters returns the durable compression counters for id, defaulting missing, negative, or invalid values to zero.
	Counters(ctx context.Context, id string) (Counters, error)
	// SetCounter writes value (clamped to >= 0) for counter on id regardless of which process owns the session. Returns an error for
	// an invalid Counter.
	SetCounter(ctx context.Context, id string, counter Counter, value int) error
	// Overloaded atomically increments the overload counter for id and returns the new value and true, or 0 and false if id is empty
	// or missing.
	Overloaded(ctx context.Context, id string) (int, bool, error)
	// SetRecovery sets the compression recovery deadline for id, or clears it if deadline is zero or before the Unix epoch.
	SetRecovery(ctx context.Context, id string, deadline time.Time) error
}

// ChainLimit caps the number of continuation steps followed when walking a compression chain.
const ChainLimit = 1000

// Counters holds durable compression counters for a session (all counts >= 0).
type Counters struct {
	// Fallback counts consecutive summaries that fell back to plain truncation without a summary model.
	Fallback int
	// Ineffective counts consecutive compressions that did not meaningfully reduce context size.
	Ineffective int
	// Overload counts consecutive summaries aborted because the summary model remained overloaded.
	Overload int
	// Recovery is the cooldown deadline to prevent compression thrashing (zero means inactive).
	Recovery time.Time
	// Compressions counts compactions and continuations up to this session; SetCounter never modifies it.
	Compressions int
}

// Counter identifies a durable compression counter written by SetCounter.
type Counter int

const (
	// CounterFallback corresponds to Counters.Fallback.
	CounterFallback Counter = iota + 1
	// CounterIneffective corresponds to Counters.Ineffective.
	CounterIneffective
	// CounterOverload corresponds to Counters.Overload.
	CounterOverload
)

// Forked reports whether session has a non-empty parent relation other than RelationContinuation (such as branch, subagent, fork, or
// spawned), starting its own compression lineage.
func Forked(session *sessionsv1.Session) bool {
	relation := session.GetRelation()
	return relation != "" && relation != RelationContinuation
}
