package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sessions of the profile this process runs, of every profile for none, and what each is doing, by id, as this process's own window sees
// them
func (a *Agent) Live(profile string) []*agentv1.LiveSession {
	return a.liveIn(a.ctx, profile, "", true)
}

// Sessions of the profile this process runs, of every profile for none, and what each is doing, by id: the records read in one call to
// the store, the runs read under their locks with nothing read from the store meanwhile. Mine says whether the window asking may write it
func (a *Agent) liveIn(ctx context.Context, profile, window string, own bool) []*agentv1.LiveSession {
	runs := a.held()
	if len(runs) == 0 {
		return []*agentv1.LiveSession{}
	}
	records := map[string]*sessionsv1.Session{}
	if store, err := a.store(); err == nil {
		if owned, err := store.Owned(ctx, profile); err == nil {
			for _, session := range owned {
				records[session.GetId()] = session
			}
		}
	}
	out := make([]*agentv1.LiveSession, 0, len(runs))
	for _, r := range runs {
		id := r.sessionID()
		session := records[id]
		r.mu.Lock()
		if profile != "" && r.profile != profile {
			r.mu.Unlock()
			continue
		}
		watchers := 0
		for _, n := range r.life.clients {
			watchers += n
		}
		// A session waits on the person for an approval, its questions, or an account that ran out, whose question a window asks
		waiting := len(a.approvals.Pending(id)) > 0 || r.questions != nil || r.heldOn != ""
		live := &agentv1.LiveSession{SessionId: id, Busy: r.busy, Waiting: waiting,
			Watchers: int32(watchers), Holder: r.holder, Mine: a.mayWrite(r, window, own), Profile: r.profile, Surface: r.surface, Failed: r.failed,
			Activity: r.wait}
		c := r.child
		r.mu.Unlock()
		// A subagent's goal is the task it was given
		if c != nil {
			live.SubagentId, live.Goal = c.id, c.named()
		}
		if session != nil {
			live.ParentId, live.Relation, live.Title = session.GetParentId(), session.GetRelation(), session.GetTitle()
			live.ConversationId, live.Model = session.GetConversationId(), session.GetModel()
			// A subagent's session run again here after the run that started it is gone still names the subagent it is
			if live.SubagentId == "" {
				live.SubagentId = session.GetSubagentId()
			}
			live.Started = a.conversationStartOf(records, session)
			live.ProviderTitle = a.providerTitle(a.config.In(session.GetProfile()), session.GetProvider())
			if g := goalOf(session); g.held() && live.Goal == "" {
				live.Goal = g.Goal
			}
			if live.Activity == "" {
				live.Activity = session.GetActivity()
			}
		}
		out = append(out, live)
	}
	slices.SortFunc(out, func(x, y *agentv1.LiveSession) int { return strings.Compare(x.GetSessionId(), y.GetSessionId()) })
	return out
}

// When the conversation the session is part of began, read from the records given when they hold its first session
func (a *Agent) conversationStartOf(records map[string]*sessionsv1.Session, session *sessionsv1.Session) *timestamppb.Timestamp {
	if first, ok := records[session.GetConversationId()]; ok {
		return first.GetCreated()
	}
	store, err := a.store()
	if err != nil {
		return session.GetCreated()
	}
	return a.conversationStart(store, session)
}

// Lets go of a session this process runs, stopping its turn; it stays stored and goes on wherever it is written next. One this process
// does not run is refused, and one a window watches too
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
	r.mu.Unlock()
	a.close(r, "")
	return nil
}

// Lets go of a session this process runs only while no reply runs in it and no work of it goes on, as a terminal that moves to another
// server asks, which stops nothing. The test and the letting go are one step, so no reply starts between them. One a window watches is
// refused as Shut refuses it, one at work is refused as aborted, and one this process does not run needs nothing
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
	a.mu.Unlock()
	r.mu.Unlock()
	switch {
	case dropped:
		a.closed(r, held, "")
	case watched:
		return connect.NewError(connect.CodeFailedPrecondition, "That session is open in a window. Close the window to close the session.")
	case working:
		return connect.NewError(connect.CodeAborted, "A reply is running in that session.")
	}
	return nil
}

// Takes back a message the user sent and everything after it, then sends the text in its place, the model told when the person cut a
// spoken reply off first; how many messages were taken back
func (a *Agent) Edit(ctx context.Context, id string, message int64, text string, interrupted bool) (int, error) {
	r, err := a.run(id)
	if err != nil {
		return 0, err
	}
	store, err := a.store()
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	busy := r.busy
	r.mu.Unlock()
	if busy {
		return 0, errors.New("A reply is still running. Stop it first, then change your message.")
	}
	sent, err := a.sent(r)
	if err != nil {
		return 0, err
	}
	at := slices.IndexFunc(sent, func(m *sessionsv1.Message) bool { return m.GetId() == message })
	if at < 0 {
		return 0, connect.NewError(connect.CodeFailedPrecondition, "That message is no longer in the session, so nothing was changed.")
	}
	shown, err := store.Messages(a.ctx, id, sessions.Display)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, m := range shown {
		if m.GetId() >= message {
			removed++
		}
	}
	if err := a.takeBack(r, sent[at]); err != nil || strings.TrimSpace(text) == "" {
		return removed, err
	}
	return removed, a.Message(ctx, id, text, false, interrupted)
}
