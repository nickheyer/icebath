package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// EndClientClose is the end reason of a session whose last client said it was done with it and named no reason of its own.
const EndClientClose = "client_close"

const (
	// reopenedBy labels the reopening of a session that was ended while a client attached to it again.
	reopenedBy = "agent.client_reattached"
	// leftWait bounds one end or reopen of a session a client left.
	leftWait = 10 * time.Second
	// leftSweep bounds the pass over stored editor sessions when icebath stops.
	leftSweep = 5 * time.Second
	// leftPage is how many stored sessions the pass reads at a time.
	leftPage = 100
	// leftGrace bounds how long a leave waits for the streams of the client that leaves to close.
	leftGrace = 2 * time.Second
)

// unwatched waits until no client watches r and reports whether none does. A client that is done with a session closes its own
// streams as it goes, so its leave can arrive just before they close: the wait lasts at most leftGrace, and every client that
// detaches wakes it.
func (a *Agent) unwatched(ctx context.Context, r *run) bool {
	wake := make(chan struct{}, 1)
	a.ongoing.mu.Lock()
	if a.ongoing.streams == nil {
		a.ongoing.streams = map[chan struct{}]struct{}{}
	}
	a.ongoing.streams[wake] = struct{}{}
	a.ongoing.mu.Unlock()
	defer func() {
		a.ongoing.mu.Lock()
		delete(a.ongoing.streams, wake)
		a.ongoing.mu.Unlock()
	}()
	grace := time.NewTimer(leftGrace)
	defer grace.Stop()
	for {
		r.mu.Lock()
		watched := len(r.life.clients) > 0
		r.mu.Unlock()
		if !watched {
			return true
		}
		select {
		case <-wake:
		case <-grace.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// leftIdle reports whether no client watches r and nothing in it runs, waits its turn or waits for an answer.
func (a *Agent) leftIdle(r *run) bool {
	asking := len(a.approvals.Pending(r.sessionID())) > 0
	r.mu.Lock()
	defer r.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(r.life.clients) == 0 && !r.busy && !asking && !r.waitsOnUser() && !a.heldByWork(r) && !slices.ContainsFunc(r.queue, queued.listed)
}

// reasonable reports whether reason can be stored as the end reason a client gives: a short lower-case word that is not the mark
// of a summarized or imported session.
func reasonable(reason string) bool {
	if reason == "" || len(reason) > 40 || reason == sessions.EndCompression || reason == sessions.EndImported {
		return false
	}
	for i, c := range reason {
		if (c < 'a' || c > 'z') && (i == 0 || c != '_' && (c < '0' || c > '9')) {
			return false
		}
	}
	return true
}

// EndLeft ends session id for a client that is done with it, and reports whether it ended. The session stays open while another
// client watches it or while anything in it runs, waits its turn or waits for an answer, in this process or another. A session an
// editor created is ended with acp.EndDisconnect whatever reason is given; an empty reason is EndClientClose. A client that attaches
// while the end is written gets the session open again. A later message opens an ended session again.
func (a *Agent) EndLeft(ctx context.Context, id, reason string) (bool, error) {
	store, err := a.store()
	if err != nil {
		return false, err
	}
	session, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case session.GetEnded() != nil:
		return false, nil
	}
	if owner := session.GetOwner(); owner != nil && !owner.GetHere() {
		return false, nil
	}
	if session.GetSource() == acp.Source {
		reason = acp.EndDisconnect
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = EndClientClose
	}
	if !reasonable(reason) {
		return false, connect.NewError(connect.CodeInvalidArgument, "The end reason must be one short lower-case word, such as client_close.")
	}
	if r := a.here(id); r != nil && !a.leftIdle(r) {
		return false, nil
	}
	ended, err := store.Runtime().EndUnlessLedgerBusy(ctx, id, session.GetPeer().GetSessionKey(), reason)
	if err != nil || !ended {
		return false, err
	}
	// A client that attached while the end was written watches a live session, which an end mark would offer to cleanup.
	if r := a.here(id); r != nil {
		r.mu.Lock()
		watched := len(r.life.clients) > 0
		r.mu.Unlock()
		if watched {
			if _, _, err := store.ReopenClosed(ctx, id, reopenedBy, leftWait); err != nil {
				return false, err
			}
			return false, nil
		}
	}
	return true, nil
}

// editorLeft ends session id in the background if an editor created it and nobody is left in it. The stores of a stopping
// process are still open when it runs.
func (a *Agent) editorLeft(id string) {
	work := func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
		defer cancel()
		a.endEditor(ctx, id)
	}
	if !a.aside(work) {
		work()
	}
}

// endEditor ends session id if an editor created it and nobody is left in it.
func (a *Agent) endEditor(ctx context.Context, id string) {
	store, err := a.store()
	if err != nil {
		return
	}
	session, err := store.Get(ctx, id)
	if err != nil || session.GetSource() != acp.Source || session.GetEnded() != nil {
		return
	}
	if _, err := a.EndLeft(ctx, id, acp.EndDisconnect); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not end the editor session nobody is left in")
	}
}

// reopenEditor opens session id again when it was ended because its last editor left, so a session an editor watches is not
// offered to cleanup as an ended one.
func (a *Agent) reopenEditor(ctx context.Context, store sessions.Store, id string) {
	session, err := store.Get(ctx, id)
	if err != nil || session.GetEnded() == nil || session.GetEndReason() != acp.EndDisconnect {
		return
	}
	if _, _, err := store.ReopenClosed(ctx, id, reopenedBy, leftWait); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not open the editor session again for the editor that attached")
	}
}

// endEditors ends every editor session nobody is left in when icebath stops: the ones this process still holds, and the stored ones
// of the active profile that an earlier process left open.
func (a *Agent) endEditors(held []string) {
	ctx, cancel := context.WithTimeout(context.Background(), leftSweep)
	defer cancel()
	for _, id := range held {
		a.endEditor(ctx, id)
	}
	store, err := a.store()
	if err != nil {
		return
	}
	for offset := 0; ctx.Err() == nil; offset += leftPage {
		found, more, err := store.List(ctx, &sessionsv1.Filter{Source: acp.Source, IncludeEmpty: true, IncludeHidden: true, IncludeArchived: true,
			Limit: leftPage, Offset: int32(offset)})
		if err != nil {
			return
		}
		for _, session := range found {
			if session.GetEnded() == nil && !slices.Contains(held, session.GetId()) {
				a.endEditor(ctx, session.GetId())
			}
		}
		if !more {
			return
		}
	}
}

func (s *service) Leave(ctx context.Context, request *agentv1.LeaveRequest) (*agentv1.LeaveResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	// Ending a session another window holds needs the right to write to it.
	if !s.mayEnd(ctx, request.GetSessionId()) {
		return &agentv1.LeaveResponse{}, nil
	}
	// The client's own streams may still be closing as it leaves: the end waits a moment for them.
	if r := s.agent.here(request.GetSessionId()); r != nil {
		s.agent.unwatched(ctx, r)
	}
	ended, pending, err := s.agent.leftBy(ctx, request.GetSessionId(), request.GetReason())
	if err != nil {
		return nil, err
	}
	return &agentv1.LeaveResponse{Ended: ended, Pending: pending}, nil
}
