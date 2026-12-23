package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// rosterGoal is the most characters of a subagent's goal a roster row carries.
const rosterGoal = 160

// rostered is one piece of running work and the session that owns it.
type rostered struct {
	owner string
	task  *agentv1.RosterTask
}

// Roster lists the sessions stored in profile that still have top-level subagents or background commands running in this process. It
// reads the spawn tree and the job table, so it answers for sessions no client has open. A session of another profile is never named.
func (a *Agent) Roster(ctx context.Context, profile string) ([]*agentv1.RosterSession, error) {
	var work []rostered
	for _, c := range a.tree.snapshot() {
		// Nested subagents are their parent's work: the roster counts what the session itself started.
		if c.depth > 1 {
			continue
		}
		top := c.root()
		if top.profileName() != profile {
			continue
		}
		work = append(work, rostered{owner: top.sessionID(), task: c.rostered()})
	}
	if a.terminal != nil {
		for _, view := range a.terminal.Jobs.Views("") {
			if view.Status == "running" && view.Profile == profile && view.Session != "" {
				work = append(work, rostered{owner: view.Session})
			}
		}
	}
	if len(work) == 0 {
		return nil, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	rows := map[string]*agentv1.RosterSession{}
	// Session each owner resolves to, "" when the profile's store does not hold it.
	stored := map[string]string{}
	for _, item := range work {
		id, known := stored[item.owner]
		if !known {
			id, err = a.rosterOwner(ctx, store, profile, item.owner, rows)
			if err != nil {
				return nil, err
			}
			stored[item.owner] = id
		}
		if id == "" {
			continue
		}
		row := rows[id]
		if item.task == nil {
			row.Background++
			continue
		}
		row.Subagents++
		row.Tasks = append(row.Tasks, item.task)
	}
	out := make([]*agentv1.RosterSession, 0, len(rows))
	for _, row := range rows {
		slices.SortFunc(row.Tasks, func(x, y *agentv1.RosterTask) int {
			return cmp.Or(x.GetStarted().AsTime().Compare(y.GetStarted().AsTime()), strings.Compare(x.GetSubagentId(), y.GetSubagentId()))
		})
		out = append(out, row)
	}
	slices.SortFunc(out, func(x, y *agentv1.RosterSession) int { return strings.Compare(x.GetSessionId(), y.GetSessionId()) })
	return out, nil
}

// rosterOwner resolves the session that owns a piece of work to the stored session that continues it, adding its row to rows. It
// returns "" for a session the profile's store does not hold, so a caller never learns another profile's sessions.
func (a *Agent) rosterOwner(ctx context.Context, store sessions.Store, profile, owner string, rows map[string]*agentv1.RosterSession) (string, error) {
	session, err := store.Get(ctx, owner)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case session.GetProfile() != profile:
		return "", nil
	}
	// Compaction ends a session and continues it under a new ID: the row a client lists is the continuation.
	if session.GetEndReason() == sessions.EndCompression {
		if tip, err := store.Tip(ctx, owner); err == nil && tip != "" && tip != owner {
			if continued, err := store.Get(ctx, tip); err == nil && continued.GetProfile() == profile {
				session = continued
			}
		}
	}
	id := session.GetId()
	if rows[id] == nil {
		rows[id] = &agentv1.RosterSession{SessionId: id, Title: session.GetTitle()}
	}
	return id, nil
}

// rostered returns the subagent as a roster task.
func (c *child) rostered() *agentv1.RosterTask {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.RosterTask{SubagentId: c.id, Goal: strs.Clip(strs.Line(c.goal), rosterGoal), Status: c.status,
		Started: timestamppb.New(c.started)}
}
