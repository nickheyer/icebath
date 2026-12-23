package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Live returns active sessions for profile (or all profiles if empty), sorted by start time.
func (a *Agent) Live(profile string) []*agentv1.LiveSession {
	live, _ := a.liveIn(a.ctx, profile, "", true)
	return live
}

// liveIn returns active sessions for profile (or all profiles if empty), sorted by start time, setting Mine from window/own and
// Touched from the sessions window wrote to.
// It falls back to cached records on store errors (I1/I2) and triggers ownership reclaim when lapsed (I4).
func (a *Agent) liveIn(ctx context.Context, profile, window string, own bool) ([]*agentv1.LiveSession, error) {
	runs := a.held()
	if len(runs) == 0 {
		return []*agentv1.LiveSession{}, nil
	}
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = r.sessionID()
	}
	store, err := a.store()
	records := map[string]*sessionsv1.Session{}
	if err == nil {
		var read []*sessionsv1.Session
		if read, err = store.Sessions(ctx, ids); err == nil {
			for _, session := range read {
				records[session.GetId()] = session
			}
		}
	}
	unread := err
	if unread != nil {
		store = nil
	}
	out := make([]*agentv1.LiveSession, 0, len(runs))
	var missing error
	for _, r := range runs {
		id := r.sessionID()
		r.mu.Lock()
		if profile != "" && r.profile != profile || !server.Reaches(ctx, r.profile) {
			r.mu.Unlock()
			continue
		}
		read := records[id]
		// While a compression transition moves the run to the continuation session, use the cached record.
		if read.GetEndReason() == sessions.EndCompression {
			read = nil
		}
		session := read
		if session != nil {
			r.known = session
		} else {
			session = r.known
		}
		watchers := 0
		for _, n := range r.life.clients {
			watchers += n
		}
		// Mark as waiting when pending approvals or user prompts exist.
		approving := len(a.approvals.Pending(id)) > 0
		waiting := approving || r.waitsOnUser()
		// Name what the session waits on: an approval first, then the agent's questions, then an exhausted account.
		waitingOn := ""
		switch {
		case approving:
			waitingOn = promptApproval
		case r.questions != nil:
			waitingOn = promptQuestions
		case r.heldOn != "":
			waitingOn = "account"
		}
		live := &agentv1.LiveSession{SessionId: id, Busy: r.busy, Waiting: waiting, WaitingOn: waitingOn,
			Watchers: int32(watchers), Holder: r.holder, Profile: r.profile, Surface: r.surface, Failed: r.failed,
			Mine:     a.mayWrite(r, window, own) || r.holder != "" && server.Attached(ctx, id),
			Shared:   r.holder != "" && server.SharesHost(ctx),
			Activity: r.activityNow(), ProviderTitle: r.routed.provider, Model: r.routed.model}
		c := r.child
		r.mu.Unlock()
		// For subagents, use the delegated task as the goal.
		if c != nil {
			live.SubagentId, live.Goal = c.id, c.named()
		}
		if session == nil {
			missing = cmp.Or(unread, error(sessions.ErrNotFound))
			live.RootId = id
			out = append(out, live)
			continue
		}
		live.ParentId, live.Relation, live.Title = session.GetParentId(), session.GetRelation(), sessions.Named(session)
		live.ConversationId = session.GetConversationId()
		live.RootId = rootOf(ctx, store, id)
		live.Directory, live.Project = a.locatedIn(session)
		live.GitBranch = session.GetGitBranch()
		live.Model = cmp.Or(session.GetModel(), live.GetModel())
		if title := a.providerTitle(a.config.In(session.GetProfile()), session.GetProvider()); session.GetProvider() != "" && title != "" {
			live.ProviderTitle = title
		}
		// Preserve subagent ID when a subagent session reopens after its parent task ended.
		if live.SubagentId == "" {
			live.SubagentId = session.GetSubagentId()
		}
		live.Started = a.startOf(r, store, session)
		if g := goalOf(session); g.held() && live.Goal == "" {
			live.Goal = g.Goal
		}
		if live.Activity == "" {
			live.Activity = session.GetActivity()
		}
		if read != nil && lapsed(read) {
			a.reclaim(r)
		}
		out = append(out, live)
	}
	markTouched(ctx, store, out, a.touchedBy(window))
	slices.SortFunc(out, func(x, y *agentv1.LiveSession) int {
		xs, ys := x.GetStarted(), y.GetStarted()
		xKnown := xs != nil && xs.GetSeconds() > 0 && xs.IsValid()
		yKnown := ys != nil && ys.GetSeconds() > 0 && ys.IsValid()
		switch {
		case xKnown && yKnown:
			if c := xs.AsTime().Compare(ys.AsTime()); c != 0 {
				return c
			}
		case xKnown != yKnown:
			if xKnown {
				return -1
			}
			return 1
		}
		return strings.Compare(x.GetSessionId(), y.GetSessionId())
	})
	return out, missing
}

// startOf returns the conversation start timestamp (the root session's creation time), caching it on r once confirmed.
func (a *Agent) startOf(r *run, store sessions.Store, session *sessionsv1.Session) *timestamppb.Timestamp {
	r.mu.Lock()
	started := r.beganAt
	r.mu.Unlock()
	if started != nil || session == nil {
		return started
	}
	started, sure := session.GetCreated(), true
	if first := session.GetConversationId(); first != "" && first != session.GetId() {
		switch read, err := a.firstOf(store, first); {
		case err == nil:
			started = read.GetCreated()
		case !errors.Is(err, sessions.ErrNotFound):
			sure = false
		}
	}
	if sure && started != nil {
		r.mu.Lock()
		r.beganAt = started
		r.mu.Unlock()
	}
	return started
}

// firstOf reads the root session record from store.
func (a *Agent) firstOf(store sessions.Store, id string) (*sessionsv1.Session, error) {
	if store == nil {
		return nil, errors.New("session store is unavailable")
	}
	return store.Get(a.ctx, id)
}

// lapsed reports whether an unended running session no longer belongs to this process.
func lapsed(session *sessionsv1.Session) bool {
	return session.GetEnded() == nil && !session.GetOwner().GetHere()
}

// Shut stops and releases an open unwatched session from this process.
func (a *Agent) Shut(id string) error {
	r := a.here(id)
	if r == nil {
		return connect.NewError(connect.CodeNotFound, "That session is not open, so there is nothing to close.")
	}
	r.mu.Lock()
	watched := 0
	for _, n := range r.life.clients {
		watched += n
	}
	if watched > 0 {
		r.mu.Unlock()
		return connect.NewError(connect.CodeFailedPrecondition, "That session is open in a window. Close the window to close the session.")
	}
	r.halts(hooks.StopClosed)
	r.holder, r.life.gone = "", ""
	r.mu.Unlock()
	a.close(r, "")
	return nil
}

// ShutIdle releases a session only if no watchers, active turns, or background work hold it.
func (a *Agent) ShutIdle(id string) error {
	r := a.here(id)
	if r == nil {
		return nil
	}
	held := r.sessionID()
	r.mu.Lock()
	a.mu.Lock()
	watched := len(r.life.clients) > 0
	working := r.busy || a.heldByWork(r)
	dropped := !watched && !working && a.ctx.Err() == nil && a.drop(r)
	if dropped {
		r.holder, r.life.gone = "", ""
	}
	a.mu.Unlock()
	r.mu.Unlock()
	switch {
	case dropped:
		// Flush cache clock before transferring the session to another server.
		a.cacheDrop(r)
		a.closed(r, held, "")
	case watched:
		return connect.NewError(connect.CodeFailedPrecondition, "That session is open in a window. Close the window to close the session.")
	case working:
		return connect.NewError(connect.CodeAborted, "A reply is running in that session.")
	}
	return nil
}

// Edit truncates the session at message, optionally resends text, and returns the number of removed display messages.
func (a *Agent) Edit(ctx context.Context, id string, message int64, text string, interrupted bool) (int, error) {
	removed, _, err := a.edit(ctx, id, message, text, interrupted, "")
	return removed, err
}

// edit rewinds the session to message, resends text when it is not empty, and returns how many messages were removed with the hint
// naming the files the rewound replies changed. A rewind that resends carries no hint, because the new reply works on those files.
// interrupted and heard say the user cut off a spoken reply first, and what they had heard of it.
func (a *Agent) edit(ctx context.Context, id string, message int64, text string, interrupted bool, heard string) (int, *agentv1.UndoHint,
	error) {
	r, err := a.run(id)
	if err != nil {
		return 0, nil, err
	}
	id = r.sessionID()
	store, err := a.store()
	if err != nil {
		return 0, nil, err
	}
	r.mu.Lock()
	busy := r.busy
	r.mu.Unlock()
	if busy {
		return 0, nil, errors.New("A reply is still running. Stop it first, then change your message.")
	}
	history, sent, err := a.sent(r)
	if err != nil {
		return 0, nil, err
	}
	at := slices.IndexFunc(sent, func(m *sessionsv1.Message) bool { return m.GetId() == message })
	if at < 0 {
		return 0, nil, connect.NewError(connect.CodeFailedPrecondition, "That message is no longer in the session, so nothing was changed.")
	}
	shown, err := store.Messages(a.ctx, id, sessions.Display)
	if err != nil {
		return 0, nil, err
	}
	removed := 0
	for _, m := range shown {
		if m.GetId() >= message {
			removed++
		}
	}
	since := a.spanStart(r, sent[at])
	if _, err := a.takeBack(r, history, at, message, false); err != nil {
		return removed, nil, err
	}
	if strings.TrimSpace(text) == "" {
		return removed, a.undoFiles(r, since), nil
	}
	return removed, nil, a.wrote(ctx, id, writing{text: text, interrupted: interrupted, cutHeard: heard,
		byline: byline{author: tools.AuthorOf(ctx)}})
}
