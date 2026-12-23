package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentsummary "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	agentusage "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/usage"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Phases of a session a window leaves behind: a reply runs, or the session waits for the person.
const (
	phaseReplying = "replying"
	phaseWaiting  = "waiting"
)

// closedViewGrace is how long the server waits, after a window closed its last view of a session, before it releases the session's
// run: a window that opens the session again within it keeps the run.
const closedViewGrace = 500 * time.Millisecond

// streamer is a window tracker that tells whether a window holds a stream to the server right now, beyond its reconnect grace.
type streamer interface {
	Streaming(id string) bool
}

// viewClosed releases r's run once window closed its last view of the session and still holds streams to the server, so it closed the
// view instead of losing its connection: the session is released when nothing in it runs or waits, no other client shows it, it is no
// subagent's, and the window could write to it. A window that lost its connection keeps the session for its reconnect grace instead
// (park, armOrphan).
func (a *Agent) viewClosed(r *run, window string) {
	if window == "" || window == "-" {
		return
	}
	time.AfterFunc(closedViewGrace, func() {
		defer a.sparedFor(r, "", "releasing a session a window closed")
		if a.ctx.Err() != nil || !a.holds(r) {
			return
		}
		a.mu.Lock()
		windows := a.life.windows
		a.mu.Unlock()
		tracker, ok := windows.(streamer)
		if !ok || !tracker.Streaming(window) {
			return
		}
		id := r.sessionID()
		asking := len(a.approvals.Pending(id)) > 0
		r.mu.Lock()
		free := len(r.life.clients) == 0 && !r.busy && !asking && !r.waitsOnUser() && !r.delegated && r.child == nil &&
			(r.holder == "" || r.holder == window)
		r.mu.Unlock()
		if !free {
			return
		}
		if err := a.ShutIdle(id); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("A session a window closed stayed open")
		}
	})
}

// departed lists what the calling window holds or wrote to, in the order it first wrote to each, then the sessions it holds without
// having written to them, each with when the window first wrote to it (zero for one it only holds).
func (a *Agent) departed(window string) ([]string, map[string]time.Time) {
	since := a.touchedSince(window)
	ids := slices.SortedFunc(maps.Keys(since), func(x, y string) int { return since[x].Compare(since[y]) })
	for _, r := range a.held() {
		if id := r.sessionID(); r.heldBy() == window && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, since
}

// Depart leaves every session the calling window holds or wrote to, as Leave leaves one, and forgets what the window wrote to.
func (s *service) Depart(ctx context.Context, request *agentv1.DepartRequest) (*agentv1.DepartResponse, error) {
	reason := strings.TrimSpace(request.GetReason())
	if reason != "" && !reasonable(reason) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The end reason must be one short lower-case word, such as client_close.")
	}
	window := server.WindowID(ctx)
	out := &agentv1.DepartResponse{}
	if window == "" {
		return out, nil
	}
	store, err := s.agent.store()
	if err != nil {
		return nil, err
	}
	ids, _ := s.agent.departed(window)
	for _, id := range ids {
		session, err := store.Get(ctx, id)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			continue
		case err != nil:
			return nil, err
		}
		if !server.Reaches(ctx, session.GetProfile()) || !s.mayEnd(ctx, id) {
			continue
		}
		// The window's own streams may still be closing as it departs: the end waits a moment for them.
		if r := s.agent.here(id); r != nil {
			s.agent.unwatched(ctx, r)
		}
		ended, pending, messages, err := s.agent.leftBy(ctx, id, reason)
		if err != nil {
			return nil, err
		}
		out.Sessions = append(out.Sessions, &agentv1.Departed{SessionId: id, Profile: session.GetProfile(), Ended: ended, Pending: pending,
			Messages: messages})
	}
	s.agent.untouch(window)
	return out, nil
}

// Parting says, for each session the calling window holds or wrote to, what keeps running if the window departs now and what happened
// in it since the window first wrote to it.
func (s *service) Parting(ctx context.Context, _ *agentv1.PartingRequest) (*agentv1.PartingResponse, error) {
	window := server.WindowID(ctx)
	out := &agentv1.PartingResponse{}
	if window == "" {
		return out, nil
	}
	store, err := s.agent.store()
	if err != nil {
		return nil, err
	}
	ids, since := s.agent.departed(window)
	for _, id := range ids {
		session, err := store.Get(ctx, id)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			continue
		case err != nil:
			return nil, err
		}
		if !server.Reaches(ctx, session.GetProfile()) {
			continue
		}
		visit, err := s.agent.visited(ctx, session, since[id])
		if err != nil {
			return nil, err
		}
		out.Sessions = append(out.Sessions, s.agent.parting(session, visit))
	}
	return out, nil
}

// parting describes what keeps running in session after the window departs, with visit what happened in it.
func (a *Agent) parting(session *sessionsv1.Session, visit *agentv1.VisitResponse) *agentv1.PartingSession {
	id := session.GetId()
	part := &agentv1.PartingSession{SessionId: id, Title: session.GetTitle(), Profile: session.GetProfile(), Visit: visit}
	settings := a.config.In(session.GetProfile())
	if settings.GetBool(sessionsconfig.AutoContinueEnabled) {
		part.ResumesWithinSeconds = int64(max(settings.GetDuration(sessionsconfig.AutoContinueFreshness), 0) / time.Second)
	}
	r := a.here(id)
	if r == nil {
		return part
	}
	asking := len(a.approvals.Pending(id)) > 0
	r.mu.Lock()
	switch {
	case asking || r.waitsOnUser():
		part.Phase = phaseWaiting
	case r.busy:
		part.Phase = phaseReplying
	}
	part.Background = int32(r.background)
	r.mu.Unlock()
	for _, c := range a.tree.snapshot() {
		if c.root() == r {
			part.Subagents++
		}
	}
	part.Words = partingWords(cmp.Or(strs.Line(session.GetTitle()), id), part)
	return part
}

// partingWords says in one sentence what keeps running in the session named name after a window departs, or nothing when nothing does.
func partingWords(name string, part *agentv1.PartingSession) string {
	name = "“" + name + "”"
	var said []string
	switch part.GetPhase() {
	case phaseWaiting:
		said = append(said, name+" is waiting for an answer, which any client of the session can give.")
	case phaseReplying:
		said = append(said, name+" is still replying, and goes on after you leave.")
	}
	if n := int(part.GetSubagents()); n > 0 {
		said = append(said, name+" has "+strs.Count(n, "subagent")+" working, which go on after you leave.")
	}
	if n := int(part.GetBackground()); n > 0 {
		said = append(said, name+" has "+strs.Count(n, "background command")+" running, which go on after you leave.")
	}
	return strings.Join(said, " ")
}

// Visit sums up what happened in a session since a time, from its stored transcript.
func (s *service) Visit(ctx context.Context, request *agentv1.VisitRequest) (*agentv1.VisitResponse, error) {
	session, err := s.agent.inScope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	since, until := time.Time{}, time.Time{}
	if request.GetSince() != nil {
		since = request.GetSince().AsTime()
	}
	if request.GetUntil() != nil {
		until = request.GetUntil().AsTime()
	}
	return s.agent.visitedTo(ctx, session, since, until)
}

// visited sums up session from since, the whole session when since is zero, across the sessions its context compaction continued
// from.
func (a *Agent) visited(ctx context.Context, session *sessionsv1.Session, since time.Time) (*agentv1.VisitResponse, error) {
	return a.visitedTo(ctx, session, since, time.Time{})
}

// visitedTo is visited over the span from since to until, exclusive, an unset until reaching the newest message.
func (a *Agent) visitedTo(ctx context.Context, session *sessionsv1.Session, since, until time.Time) (*agentv1.VisitResponse, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	id := session.GetId()
	messages, err := store.Conversation(ctx, id, sessions.Display, true)
	if err != nil {
		return nil, err
	}
	var kept []*sessionsv1.Message
	for _, message := range messages {
		at := message.GetTime()
		if message.GetRemoved() || at != nil && (!since.IsZero() && at.AsTime().Before(since) || !until.IsZero() && !at.AsTime().Before(until)) {
			continue
		}
		kept = append(kept, message)
	}
	visit := agentsummary.Visit{ID: id, Title: strs.Line(session.GetTitle()), Messages: len(kept)}
	usage := &sessionsv1.Usage{}
	for _, message := range kept {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			if display := message.GetDisplay(); display != "hidden" && display != cardDisplay {
				visit.Mine++
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			visit.Calls += len(message.GetToolCalls())
			if spent := message.GetSpent(); spent != nil {
				usage = agentusage.Sum(usage, spent)
			}
		}
	}
	visit.Tally, visit.Spent = turns.Tallied(kept)
	start, end := since, time.Time{}
	for _, message := range kept {
		if at := message.GetTime(); at != nil {
			if start.IsZero() {
				start = at.AsTime()
			}
			end = at.AsTime()
		}
	}
	if !start.IsZero() && end.After(start) {
		visit.Lasted = end.Sub(start)
	}
	added, removed, _ := visit.Tally.Lines()
	out := &agentv1.VisitResponse{SessionId: id, Title: visit.Title, DurationMs: visit.Lasted.Milliseconds(), Messages: int32(visit.Messages),
		FromYou: int32(visit.Mine), ToolCalls: int32(visit.Calls), Usage: usage, FilesEdited: int32(visit.Tally.Files()),
		LinesAdded: int32(added), LinesRemoved: int32(removed), Resume: "/resume " + id, Lines: visit.Lines(),
		Line: agentsummary.Words(visit.Lasted, visit.Tally, visit.Spent)}
	if !start.IsZero() {
		out.Since = timestamppb.New(start)
	}
	return out, nil
}
