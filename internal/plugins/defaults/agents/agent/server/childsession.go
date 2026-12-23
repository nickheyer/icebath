package server

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// childSession finds the newest continuation segment of a subagent session matching id under the current session's lineage.
// Only subagent launches and compression continuations qualify (excluding branches and forks), returning "" if none exists.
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
	// This finds the leaf segment that no other owned segment continues via compression.
	// Store ordering is newest-first because timestamps can tie or step backward during compaction.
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

// lineageReader caches store lookups and ancestor verdicts across segments of a subagent lookup.
type lineageReader struct {
	ctx       context.Context
	store     sessions.Store
	ancestors map[string]bool
	// Cached sessions by ID, with nil entries recording missing sessions.
	rows     map[string]*sessionsv1.Session
	verdicts map[string]bool
}

// get returns the stored session for id, or nil if not found.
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

// continues reports whether row continues its parent via compression.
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

// owns walks parent links to check whether id descends from an ancestor via subagent or compression-continuation hops, stopping on cycles.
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
