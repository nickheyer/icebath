package skills

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/skills/pending"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Actor constants recorded in the skill change ledger.
const (
	ActorAgent   = "agent"
	ActorCurator = "curator"
	ActorUser    = "user"
)

type reviewKey struct{}

type actorKey struct{}

type attendedKey struct{}

// review tracks skill file paths read during a background review turn.
type review struct {
	mu   sync.Mutex
	read map[string]bool
}

// Review returns a context for a background skill review pass enforcing read-before-write and curator ownership guards.
func Review(ctx context.Context) context.Context {
	return context.WithValue(ctx, reviewKey{}, &review{read: map[string]bool{}})
}

func reviewing(ctx context.Context) *review {
	r, _ := ctx.Value(reviewKey{}).(*review)
	return r
}

// Attended marks a review context as user-initiated so unattended-only gates stand down while review guards stay active.
func Attended(ctx context.Context) context.Context {
	return context.WithValue(ctx, attendedKey{}, true)
}

// Reviewing reports whether ctx is executing inside a review pass.
func Reviewing(ctx context.Context) bool {
	return reviewing(ctx) != nil
}

// Unattended reports whether ctx is an automated review pass not requested interactively by the user.
func Unattended(ctx context.Context) bool {
	attended, _ := ctx.Value(attendedKey{}).(bool)
	return reviewing(ctx) != nil && !attended
}

// Origin returns the pending queue origin constant for ctx.
func Origin(ctx context.Context) string {
	switch {
	case reviewing(ctx) != nil:
		return pending.Review
	case actor(ctx) == ActorCurator:
		return pending.Curator
	}
	return pending.Foreground
}

// As returns a context attributing skill modifications in the ledger to actor.
func As(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// actor resolves the active actor for ctx, defaulting to ActorCurator inside reviews and ActorAgent otherwise.
func actor(ctx context.Context) string {
	if a, _ := ctx.Value(actorKey{}).(string); a == ActorAgent || a == ActorCurator || a == ActorUser {
		return a
	}
	if reviewing(ctx) != nil {
		return ActorCurator
	}
	return ActorAgent
}

// MarkRead records path as read during the active review context so subsequent edits are permitted.
func MarkRead(ctx context.Context, path string) {
	markRead(ctx, path)
}

func markRead(ctx context.Context, path string) {
	r := reviewing(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.read[fsx.Resolved(path)] = true
}

// readInReview reports whether path was read in the active review context.
func readInReview(ctx context.Context, path string) bool {
	r := reviewing(ctx)
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.read[fsx.Resolved(path)]
}
