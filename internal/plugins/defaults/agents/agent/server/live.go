package server

import (
	"cmp"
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

// Live returns what the running sessions on the profile are doing, or on every profile for an empty profile, sorted by start time, as this
// process's own window sees them.
func (a *Agent) Live(profile string) []*agentv1.LiveSession {
	live, _ := a.liveIn(a.ctx, profile, "", true)
	return live
}

// liveIn returns what the running sessions on the profile are doing, or on every profile for an empty profile, sorted by start time. Mine in each
// says whether the window asking may write that session.
//
// I1: every running session is listed with every detail filled, however long it has run or sat idle. Its record is read by its id,
// whichever process the store has as its owner, so a session with lapsed ownership, or one that a compression just continued, keeps its
// details. Its name is its title, otherwise the opening words in its first message (sessions.Named), never its id. Its model and provider
// fall back on the route that its state last showed while its record has neither, and its conversation start is read once and kept
// (startOf).
//
// I2: a read that fails never empties a detail. Each run keeps its record as last read and falls back on it. The error is returned only
// when a run has no record read at all and the store can't be read, and a caller then keeps the list it has rather than send this one.
//
// I4: a running session with a record that no longer has this process as its owner is taken back (reclaim).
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
		if profile != "" && r.profile != profile {
			r.mu.Unlock()
			continue
		}
		read := records[id]
		// A session that a compression just continued gave its title to its continuation, which the run moves to a moment later, so the
		// record as last read is used until then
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
		// A session waits on the user for an approval, for answers to its questions, or for a choice about an account that ran out, which a
		// window asks
		waiting := len(a.approvals.Pending(id)) > 0 || r.waitsOnUser()
		live := &agentv1.LiveSession{SessionId: id, Busy: r.busy, Waiting: waiting,
			Watchers: int32(watchers), Holder: r.holder, Mine: a.mayWrite(r, window, own), Profile: r.profile, Surface: r.surface, Failed: r.failed,
			Activity: r.activityNow(), ProviderTitle: r.routed.provider, Model: r.routed.model}
		c := r.child
		r.mu.Unlock()
		// A subagent's goal is the task it was given
		if c != nil {
			live.SubagentId, live.Goal = c.id, c.named()
		}
		if session == nil {
			missing = cmp.Or(unread, error(sessions.ErrNotFound))
			out = append(out, live)
			continue
		}
		live.ParentId, live.Relation, live.Title = session.GetParentId(), session.GetRelation(), sessions.Named(session)
		live.ConversationId = session.GetConversationId()
		live.Directory, live.Project = a.locatedIn(session)
		live.GitBranch = session.GetGitBranch()
		live.Model = cmp.Or(session.GetModel(), live.GetModel())
		if title := a.providerTitle(a.config.In(session.GetProfile()), session.GetProvider()); session.GetProvider() != "" && title != "" {
			live.ProviderTitle = title
		}
		// A subagent's session that runs again here after its starting run ended still has its subagent id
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

// startOf returns when the run's conversation began: when the first session in its compression chain was made. It is read once and kept
// in the run, because it never changes, so a session far down a chain of compressions keeps its start. A read that fails, or a store that
// can't be reached (nil), gives the session's own start this time, and the start is read again next time.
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

// firstOf reads the first session record in a conversation. A store that can't be reached (nil) gives an error other than ErrNotFound.
func (a *Agent) firstOf(store sessions.Store, id string) (*sessionsv1.Session, error) {
	if store == nil {
		return nil, errors.New("the session store can't be reached")
	}
	return store.Get(a.ctx, id)
}

// lapsed reports whether a running session's record no longer has this process as its owner, while the session did not end. A compression
// ends the session it continues, which then belongs to nobody.
func lapsed(session *sessionsv1.Session) bool {
	return session.GetEnded() == nil && !session.GetOwner().GetHere()
}

// Lets go of a session this process runs, stopping its turn. It stays stored and goes on wherever it is written next. One this process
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
		// The session goes on in another server, which keeps its prompt cache from the stored clock
		a.cacheDrop(r)
		a.closed(r, held, "")
	case watched:
		return connect.NewError(connect.CodeFailedPrecondition, "That session is open in a window. Close the window to close the session.")
	case working:
		return connect.NewError(connect.CodeAborted, "A reply is running in that session.")
	}
	return nil
}

// Takes back a message the user sent and everything after it, then sends the text in its place, the model told when the user cut a
// spoken reply off first. How many messages were taken back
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
	history, sent, err := a.sent(r)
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
	if _, err := a.takeBack(r, history, at, message, false); err != nil || strings.TrimSpace(text) == "" {
		return removed, err
	}
	return removed, a.Message(ctx, id, text, false, interrupted)
}
