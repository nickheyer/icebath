package server

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// childSession returns the stored session a subagent of the session's spawn tree runs or ran in last, found by its id after the spawn
// tree forgot it: the newest segment of the subagent's own compression chain. A subagent id is short and random, so a session that
// carries it counts only when its chain of parents reaches the session or a session of its compression chain, and each hop of that chain
// is a subagent's start under the agent that delegated it or a continuation of a session that compression ended. A branch, a fork or any
// other session never lends its subagents. Empty when no such session is stored.
func (a *Agent) childSession(ctx context.Context, session, id string, lineage func() []string) (string, error) {
	if id == "" {
		return "", nil
	}
	ancestors := map[string]bool{}
	for _, s := range append([]string{session}, lineage()...) {
		if s != "" {
			ancestors[s] = true
		}
	}
	if len(ancestors) == 0 {
		return "", nil
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	candidates, err := store.SubagentSessions(ctx, id)
	if err != nil || len(candidates) == 0 {
		return "", err
	}
	look := &lineageReader{ctx: ctx, store: store, ancestors: ancestors, rows: map[string]*sessionsv1.Session{}, verdicts: map[string]bool{}}
	var owned []string
	for _, candidate := range candidates {
		ok, err := look.owns(candidate)
		if err != nil {
			return "", err
		}
		if ok {
			owned = append(owned, candidate)
		}
	}
	held := map[string]bool{}
	for _, s := range owned {
		held[s] = true
	}
	// Every segment carries the subagent's id, so the newest one is the owned segment that no owned segment continues. The store lists the
	// newest first, and its start time only orders a tie, since the clock can step back between the two rows of a compression
	continued := map[string]bool{}
	for _, s := range owned {
		row, err := look.get(s)
		if err != nil {
			return "", err
		}
		if row == nil || !held[row.GetParentId()] {
			continue
		}
		hop, err := look.continues(row)
		if err != nil {
			return "", err
		}
		if hop {
			continued[row.GetParentId()] = true
		}
	}
	for _, s := range owned {
		if !continued[s] {
			return s, nil
		}
	}
	return "", nil
}

// lineageReader walks the parents of stored sessions for one lookup of childSession: each row read from the store once, and the verdict of
// every row a walk passed kept, since the segments of one subagent share the chain above them
type lineageReader struct {
	ctx       context.Context
	store     sessions.Store
	ancestors map[string]bool
	// Rows read so far by id, nil for a session the store does not have
	rows     map[string]*sessionsv1.Session
	verdicts map[string]bool
}

// get returns the stored session with the id, nil when the store does not have it
func (l *lineageReader) get(id string) (*sessionsv1.Session, error) {
	if row, ok := l.rows[id]; ok {
		return row, nil
	}
	row, err := l.store.Get(l.ctx, id)
	if errors.Is(err, sessions.ErrNotFound) {
		row, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	l.rows[id] = row
	return row, nil
}

// continues reports whether the session continues its parent where compression ended the parent
func (l *lineageReader) continues(row *sessionsv1.Session) (bool, error) {
	if row.GetRelation() != sessions.RelationContinuation || row.GetParentId() == "" {
		return false, nil
	}
	parent, err := l.get(row.GetParentId())
	if err != nil || parent == nil {
		return false, err
	}
	return parent.GetEndReason() == sessions.EndCompression, nil
}

// owns reports whether the chain of parents of the session reaches one of the ancestors, each hop the start of a subagent under the agent
// that delegated it or a continuation of a session compression ended. A row met twice ends the walk as a cycle. Each rotation of a
// long-lived subagent is a hop, so the walk has no other bound
func (l *lineageReader) owns(id string) (bool, error) {
	seen := map[string]bool{}
	var walked []string
	verdict := false
	current, err := l.get(id)
	for err == nil && current != nil {
		at := current.GetId()
		if known, ok := l.verdicts[at]; ok {
			verdict = known
			break
		}
		if l.ancestors[at] {
			verdict = true
			break
		}
		if seen[at] {
			break
		}
		seen[at] = true
		walked = append(walked, at)
		parent := current.GetParentId()
		if parent == "" {
			break
		}
		hop := current.GetRelation() == sessions.RelationSubagent
		if !hop {
			if hop, err = l.continues(current); err != nil || !hop {
				break
			}
		}
		current, err = l.get(parent)
	}
	if err != nil {
		return false, err
	}
	for _, at := range walked {
		l.verdicts[at] = verdict
	}
	return verdict, nil
}
