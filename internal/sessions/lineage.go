package sessions

import (
	"context"
	"time"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Lineage walks the tree that parents form over sessions and keeps the durable compression counters. A continuation is a child with the
// continuation relation, which only Continue makes, for a parent that it ends for compression in the same write. Every walk answers for
// an id the store does not have the way the store does: a session it does not have projects to itself, a walk from it reads it alone, and
// what belongs to it is empty. The write side of compression is Compact and Continue, and the two ends of a chain are Tip and Lineage, all
// of Compression.
type Lineage interface {
	// ReopenOrphan clears the compression end of a session that no continuation follows and that no live summary lock holds, in one
	// write, so a session that ended for compression and lost its continuation, such as one imported without its lineage, takes messages
	// again. An expired summary lock on the session is deleted in the same write, and only while it is still the lock that was read, so
	// a summarizer that renewed its lock meanwhile keeps the session closed. It reports whether it reopened the session. False writes
	// nothing, also for an empty id, a session the store does not have and a session that did not end for compression.
	ReopenOrphan(ctx context.Context, id string) (bool, error)
	// Chain lists the sessions of the compression chain walked forward from the session to its tip, the session first and the tip last,
	// without the sessions before it. At each step it takes the continuation that was compressed again, then one that did not end, then
	// the most recently active, then the latest started, then the greatest id, and it follows at most ChainLimit steps and never returns
	// to a session it passed. An empty id gives an empty list, and a session the store does not have gives the session alone.
	Chain(ctx context.Context, id string) ([]string, error)
	// Root returns the first session of the whole parent chain above the session, climbing every relation: continuations, branches,
	// subagents, forks and spawned sessions. It returns the session itself when the session has no parent or the store does not have it.
	Root(ctx context.Context, id string) (string, error)
	// ResumeTarget returns the session a resume loads: the tip of the session's compression chain, then the deepest session below that
	// tip over continuations that holds messages of any visibility, taking the latest started continuation at each step. It never passes
	// into a branch, a subagent, a fork, a spawned session or a child without a relation, such as the one a reset makes, and goes on
	// through a continuation whatever the end of the session above it. A session the store does not have resolves to itself. On a store
	// failure it returns the id it resolved so far beside the error, so a caller that has to resume anyway resumes there.
	ResumeTarget(ctx context.Context, id string) (string, error)
	// ResumeLineage lists the sessions a display resume of the session reads, oldest first: its compression lineage when every step of
	// it is a continuation of a session that ended for compression, otherwise the session alone. A branch, a subagent, a fork, a spawned
	// session, a session without a parent, an empty id and a session the store does not have read as the session alone.
	ResumeLineage(ctx context.Context, id string) ([]string, error)
	// Delegates lists the subagent sessions that belong to the session, in no set order. It walks up from the session through its
	// parents, stopping before a subagent session and after a branch. Below every session walked it takes each subagent session that
	// session started, the subagent's whole compression chain, and the subagent sessions below those in turn, recursively. A subagent
	// session itself, and a session the store does not have, give an empty list.
	Delegates(ctx context.Context, id string) ([]string, error)
	// TranscriptLineage lists the sessions the transcript of a subagent session reads, oldest first: ResumeLineage of the session, or
	// the session alone while it is not a subagent session, so a session reserved for a subagent never reads its parent's earlier
	// segments as its own. A session the store does not have reads as the session alone.
	TranscriptLineage(ctx context.Context, id string) ([]string, error)
	// Segments maps each of ids to the session that holds its conversation now, in one read: the session that the local receipt of the
	// id names, else the tip of the compression chain of a session that ended for compression, else the session itself. An id the store
	// does not have is left out.
	Segments(ctx context.Context, ids []string) (map[string]string, error)
	// AncestorPrefix returns the messages a display of the session's resume lineage shows from the sessions before the session, oldest
	// first, without their row ids. The lineage rule decides them: rows join across the sessions by message uid, a message takes the
	// place of its smallest slot, it shows its newest candidate row, and a message whose newest row of any kind was removed is left out.
	// It is empty when the resume lineage is the session alone.
	AncestorPrefix(ctx context.Context, id string) ([]*sessionsv1.Message, error)
	// Counters returns the durable compression counters of the session. A session the store does not have, and a stored count that is
	// negative or not a number, read as zero, and a recovery deadline that is not armed or not a valid time reads as the zero time.
	Counters(ctx context.Context, id string) (Counters, error)
	// SetCounter stores value under counter for the session, clamped at 0. Any process writes the counters, whichever process runs the
	// session, and the write leaves the other counters as they are. An empty id or a session the store does not have writes nothing.
	// A counter that is not one of the Counter constants is refused.
	SetCounter(ctx context.Context, id string, counter Counter, value int) error
	// Overloaded adds one to the overload counter of the session in one statement, so two processes that count at once both count, and
	// returns the new value. It reports false and writes nothing for an empty id and for a session the store does not have.
	Overloaded(ctx context.Context, id string) (int, bool, error)
	// SetRecovery arms the recovery clock of the session at deadline. A zero deadline, or one before the Unix epoch, disarms the clock.
	// Any process writes it, whichever process runs the session. An empty id or a session the store does not have writes nothing.
	SetRecovery(ctx context.Context, id string, deadline time.Time) error
}

// ChainLimit is the most continuation steps any walk of a compression chain follows, Tip and Lineage included. A real chain runs a few
// hundred segments deep, so the cap only ends a walk over a damaged chain.
const ChainLimit = 1000

// Counters are the durable compression counters of a session. A count is never below 0.
type Counters struct {
	// Fallback counts the summaries in a row that fell back to the plain cut without the summary model
	Fallback int
	// Ineffective counts the compressions in a row that left the context about as large as before
	Ineffective int
	// Overload counts the summaries in a row that gave up on a summary model that stayed overloaded
	Overload int
	// Recovery is when the recovery clock that keeps compression from thrashing runs out. The zero time means the clock is not armed
	Recovery time.Time
	// Compressions counts the compactions and continuations of the conversation up to the session. SetCounter never writes it
	Compressions int
}

// Counter names one compression counter that SetCounter stores.
type Counter int

const (
	// The Fallback field of Counters
	CounterFallback Counter = iota + 1
	// The Ineffective field of Counters
	CounterIneffective
	// The Overload field of Counters
	CounterOverload
)

// Forked reports whether the session came from its parent in a way other than as its continuation: as a branch, a subagent, a fork or a
// spawned session. Such a session starts a compression lineage of its own, and no walk of Lineage passes from its parent into it. A
// session without a parent is not forked.
func Forked(session *sessionsv1.Session) bool {
	relation := session.GetRelation()
	return relation != "" && relation != RelationContinuation
}
