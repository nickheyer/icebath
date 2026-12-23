package server

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// livePicked narrows the running sessions to the ones a session picker asked for: those in workspace, the newest limit of them, and
// with picker set their preview, last reply, pinned mark, last active time and workspace, read the way the stored session list reads
// them (internal/sessions/server listing). The order of live is kept.
func (a *Agent) livePicked(ctx context.Context, live []*agentv1.LiveSession, workspace string, limit int, picker bool) ([]*agentv1.LiveSession,
	error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" && limit <= 0 && !picker || len(live) == 0 {
		return live, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	if workspace != "" {
		ids := make([]string, len(live))
		for i, session := range live {
			ids[i] = session.GetSessionId()
		}
		kept, err := store.InWorkspace(ctx, ids, workspace)
		if err != nil {
			return nil, err
		}
		live = slices.DeleteFunc(live, func(session *agentv1.LiveSession) bool { return !slices.Contains(kept, session.GetSessionId()) })
	}
	if limit > 0 && len(live) > limit {
		// The newest limit sessions by start time stay, in their listed order.
		newest := slices.Clone(live)
		slices.SortStableFunc(newest, func(x, y *agentv1.LiveSession) int {
			return y.GetStarted().AsTime().Compare(x.GetStarted().AsTime())
		})
		cut := newest[limit-1].GetStarted().AsTime()
		kept := 0
		live = slices.DeleteFunc(live, func(session *agentv1.LiveSession) bool {
			if kept >= limit || session.GetStarted().AsTime().Before(cut) {
				return true
			}
			kept++
			return false
		})
	}
	if picker {
		a.pickerFields(ctx, store, live)
	}
	return live, nil
}

// pickerFields fills the picker fields of each running session from its current conversation segment and its conversation's first
// session.
func (a *Agent) pickerFields(ctx context.Context, store sessions.Store, live []*agentv1.LiveSession) {
	if len(live) == 0 {
		return
	}
	ids := make([]string, len(live))
	for i, session := range live {
		ids[i] = session.GetSessionId()
	}
	segments, err := store.Segments(ctx, ids)
	if err != nil {
		log.Debug().Err(err).Msg("Running sessions left out picker fields because their segments could not be read")
		return
	}
	roots := make([]string, 0, len(live))
	tips := make([]string, 0, len(live))
	for _, session := range live {
		roots = append(roots, cmp.Or(session.GetConversationId(), session.GetSessionId()))
		tips = append(tips, cmp.Or(segments[session.GetSessionId()], session.GetSessionId()))
	}
	facts, err := store.Picker(ctx, slices.Compact(slices.Sorted(slices.Values(roots))), slices.Compact(slices.Sorted(slices.Values(tips))),
		slices.Compact(slices.Sorted(slices.Values(tips))))
	if err != nil {
		log.Debug().Err(err).Msg("Running sessions left out picker fields because they could not be read")
		return
	}
	for i, session := range live {
		if root, ok := facts.Roots[roots[i]]; ok {
			session.Workspace = root.Workspace()
		} else {
			session.Workspace = sessions.PickerRoot{Directory: session.GetDirectory()}.Workspace()
		}
		segment := facts.Segments[tips[i]]
		session.Preview, session.Pinned = segment.Preview, segment.Pinned
		session.GitBranch = cmp.Or(session.GetGitBranch(), segment.Branch)
		if !segment.Active.IsZero() {
			session.LastActive = timestamppb.New(segment.Active)
		}
		session.LastReply = facts.Replies[tips[i]]
	}
}
