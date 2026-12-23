package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Ends of a session nobody closed: its last window vanished without saying it was done, or the server stopped under it. Neither
// stops the session's reply or its background work, neither drops a turn a stopped server lost, and the session can be resumed.
const (
	endOrphaned  = "orphan_reap"
	endRestarted = "startup_orphan_reap"
)

// restartIdle is the least time a session the previous server stopped under stays open, counted from its last activity: a client
// that sat idle reconnects only when it sends its next message.
const restartIdle = 6 * time.Hour

// viewerCloses holds the pending end of each session its last client left while something in it still ran, and the timers that end
// the sessions whose last window vanished without closing them.
type viewerCloses struct {
	mu      sync.Mutex
	pending map[string]*viewerClose
	orphans map[string]*orphanTimer
	// queued holds the closes waiting for the one close worker, oldest first, and working reports that the worker runs.
	queued  []queuedClose
	working bool
}

// queuedClose is a pending close of session id waiting for the close worker.
type queuedClose struct {
	id    string
	close *viewerClose
}

// orphanTimer ends a session nobody came back to when it fires.
type orphanTimer struct {
	timer *time.Timer
	// at is when it fires.
	at time.Time
	// close is the stored end it writes, for a session an earlier server stopped under, or nil for a window that vanished here.
	close *viewerClose
}

// viewerClose is the pending end of one session. Its record is stored with the session until the end is written, so a server that
// stops first ends the session after it starts again. The record carries an operation ID of its own: removing it never removes a
// newer close stored since.
type viewerClose struct {
	reason, record string
	// at is the earliest time the end may be written, for a session the previous server stopped under, or zero for any other close.
	at time.Time
	// run is the session's run when the close was made, which follows the session onto a continuation, or nil.
	run *run
	// shared reports that something besides the client that closed the session already held it then (keptBesides): only what takes
	// the session up after the close keeps a close a client asked for from ending it.
	shared bool
}

// closeRecord is the stored form of a viewerClose.
type closeRecord struct {
	Op     string `json:"op"`
	Reason string `json:"reason"`
	At     int64  `json:"at,omitempty"`
	Shared bool   `json:"shared,omitempty"`
}

// newViewerClose returns a close with reason and a fresh operation ID, which may run from at on (zero for at once), made while something
// besides the closing client held the session when shared is set.
func newViewerClose(reason string, at time.Time, shared bool) *viewerClose {
	stored := closeRecord{Op: rand.Text(), Reason: reason, Shared: shared}
	if !at.IsZero() {
		stored.At = at.Unix()
	}
	record, _ := json.Marshal(stored)
	return &viewerClose{reason: reason, record: string(record), at: at, shared: shared}
}

// viewerCloseOf reads a stored close. An unreadable record still ends its session, as an ordinary client close.
func viewerCloseOf(record string) *viewerClose {
	var stored closeRecord
	close := &viewerClose{reason: EndClientClose, record: record}
	if json.Unmarshal([]byte(record), &stored) != nil {
		return close
	}
	if reasonable(stored.Reason) {
		close.reason = stored.Reason
	}
	if stored.At > 0 {
		close.at = time.Unix(stored.At, 0)
	}
	close.shared = stored.Shared
	return close
}

// unasked reports whether reason ends a session nobody closed, which leaves its lost turns for the user to resolve.
func unasked(reason string) bool {
	return reason == endOrphaned || reason == endRestarted
}

// pendingClose returns the close pending for session id, or nil.
func (a *Agent) pendingClose(id string) *viewerClose {
	a.closes.mu.Lock()
	defer a.closes.mu.Unlock()
	return a.closes.pending[id]
}

// closePending reports whether the last client left session id and its end waits for the work still running in it. Delegations the
// session starts meanwhile run within its turn, as nobody is left to receive a result that arrives later.
func (a *Agent) closePending(id string) bool {
	return a.pendingClose(id) != nil
}

// claimClose removes close from the pending ones of id when it is still the pending one, and reports whether it was: exactly one
// caller writes a given end.
func (a *Agent) claimClose(id string, close *viewerClose) bool {
	a.closes.mu.Lock()
	defer a.closes.mu.Unlock()
	if a.closes.pending[id] != close {
		return false
	}
	delete(a.closes.pending, id)
	return true
}

// pend makes close the pending end of id unless another is pending, and reports whether it did.
func (a *Agent) pend(id string, close *viewerClose) bool {
	a.closes.mu.Lock()
	defer a.closes.mu.Unlock()
	if a.closes.pending == nil {
		a.closes.pending = map[string]*viewerClose{}
	}
	if a.closes.pending[id] != nil {
		return false
	}
	a.closes.pending[id] = close
	return true
}

// keepClose stores close for session id so it survives a server restart.
func (a *Agent) keepClose(ctx context.Context, id string, close *viewerClose) {
	store, err := a.store()
	if err != nil {
		return
	}
	if _, err := fenced(ctx, store, func(epoch authority.Epoch) (struct{}, error) {
		return struct{}{}, store.Runtime().StoreViewerClose(ctx, epoch, id, close.record)
	}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not keep the pending end of a session across a restart")
	}
}

// forgetClose removes the stored record of close for session id when it is still the one stored.
func (a *Agent) forgetClose(ctx context.Context, id string, close *viewerClose) {
	store, err := a.store()
	if err != nil {
		return
	}
	if _, err := fenced(ctx, store, func(epoch authority.Epoch) (bool, error) {
		return store.Runtime().ForgetViewerClose(ctx, epoch, id, close.record)
	}); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not remove the stored end of a session")
	}
}

// leftReason returns the end reason stored for a client that leaves a session of source: an editor's session always records the
// editor's disconnect, and a client that names none closed it.
func leftReason(source, reason string) string {
	if source == acp.Source {
		return acp.EndDisconnect
	}
	return cmp.Or(strings.TrimSpace(reason), EndClientClose)
}

// leftBy ends session id for a client that is done with it. A session nobody else watches ends now when nothing runs in it, and
// otherwise its end waits until the reply running and the messages queued in it finish: the end is stored, so a restart keeps it, and
// a client that opens the session first keeps it open. The session's own background delegations stop now either way, as nobody is
// left to receive their results. It reports whether the session ended, whether its end is pending, and what the end hooks said when it
// ended now.
func (a *Agent) leftBy(ctx context.Context, id, reason string) (ended, pending bool, messages []string, err error) {
	ended, err = a.EndLeft(ctx, id, reason)
	if err != nil {
		return false, false, nil, err
	}
	if stored := a.unorphan(id); stored != nil {
		a.forgetClose(ctx, id, stored)
	}
	store, err := a.store()
	if err != nil {
		return ended, false, nil, nil
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return ended, false, nil, nil
	}
	reason = leftReason(session.GetSource(), reason)
	if ended {
		return true, false, a.closedBy(ctx, id, reason), nil
	}
	if !a.closable(session) {
		return false, false, nil, nil
	}
	a.async.stop(id)
	close := newViewerClose(reason, time.Time{}, a.keptBesides(ctx, session))
	close.run = a.here(id)
	if !a.pend(id, close) {
		// A close already waits for this session: it ends the session the same way.
		return false, true, nil, nil
	}
	a.keepClose(ctx, id, close)
	if ended, messages := a.settleCloseTold(ctx, id); ended {
		return true, false, messages, nil
	}
	return false, a.pendingClose(id) == close, nil, nil
}

// closable reports whether session is open, held by no other server, and watched by no client, so its end may wait for its work.
func (a *Agent) closable(session *sessionsv1.Session) bool {
	if session.GetEnded() != nil {
		return false
	}
	if owner := session.GetOwner(); owner != nil && !owner.GetHere() {
		return false
	}
	r := a.here(session.GetId())
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.life.clients) == 0
}

// settleClose is settleCloseTold at a point a session goes idle with nobody to tell: what the end hooks said goes to the log.
func (a *Agent) settleClose(ctx context.Context, id string) bool {
	ended, messages := a.settleCloseTold(ctx, id)
	unheard(id, messages)
	return ended
}

// settleCloseTold writes the pending end of session id once nothing runs in it, and reports whether it ended the session with what its
// end hooks said. It runs at every point a session goes idle. A client watching the session again cancels the end. A turn a stopped
// server lost is dropped as /discard drops it, since the client that closed the session made that choice, unless nobody closed it.
func (a *Agent) settleCloseTold(ctx context.Context, id string) (bool, []string) {
	close := a.pendingClose(id)
	if close == nil || !close.at.IsZero() && time.Now().Before(close.at) {
		return false, nil
	}
	if r := a.here(id); r != nil {
		r.mu.Lock()
		watched := len(r.life.clients) > 0
		r.mu.Unlock()
		if watched {
			a.cancelClose(ctx, id)
			return false, nil
		}
		if !a.leftIdle(r) {
			return false, nil
		}
	}
	store, err := a.store()
	if err != nil {
		return false, nil
	}
	// An end nobody asked for is dropped once something besides the window that left holds the session (keptBesides), and so is an end
	// a client asked for once something took the session up after that client closed it: a chat linked to it, a loop or a heartbeat
	// started on it, or another surface such as a chat app or a scheduled run.
	if unasked(close.reason) || !close.shared {
		if session, err := store.Get(ctx, id); err == nil && a.keptBesides(ctx, session) {
			if a.claimClose(id, close) {
				a.forgetClose(ctx, id, close)
			}
			return false, nil
		}
	}
	lost, err := cutOff(ctx, store, id)
	if err != nil {
		return false, nil
	}
	if len(lost) > 0 {
		if unasked(close.reason) {
			return false, nil
		}
		if _, err := sessionsserver.DiscardTurns(ctx, store, id, nil); err != nil {
			log.Warn().Str("session", id).Err(err).Msg("A lost turn of a closed session could not be dropped, so it stays open")
			return false, nil
		}
	}
	if !a.claimClose(id, close) {
		return false, nil
	}
	ended, err := a.EndLeft(ctx, id, close.reason)
	switch {
	case err != nil:
		// The stored end stays, and the next point the session goes idle, or the next start, tries again.
		log.Warn().Str("session", id).Err(err).Msg("Could not end a session its last client left")
		a.pend(id, close)
		return false, nil
	case !ended:
		// Something was sent to the session meanwhile: its end waits for the next point the session goes idle.
		if session, err := store.Get(ctx, id); err == nil && a.closable(session) && a.pend(id, close) {
			return false, nil
		}
		a.forgetClose(ctx, id, close)
		return false, nil
	}
	a.forgetClose(ctx, id, close)
	return true, a.closedBy(ctx, id, close.reason)
}

// settleRun writes the pending end of r's session if one waits, in the background. A session that moved to a continuation while it
// waited carries its pending end along.
func (a *Agent) settleRun(r *run) {
	id := r.sessionID()
	a.closes.mu.Lock()
	pending := maps.Clone(a.closes.pending)
	a.closes.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	moved, close := "", pending[id]
	if close == nil {
		for key, waiting := range pending {
			if waiting.run == r || a.here(key) == r {
				moved, close = key, waiting
				break
			}
		}
		if close == nil || !a.claimClose(moved, close) || !a.pend(id, close) {
			return
		}
	}
	a.aside(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
		defer cancel()
		if moved != "" {
			a.forgetClose(ctx, moved, close)
			a.keepClose(ctx, id, close)
		}
		a.settleClose(ctx, id)
	})
}

// cancelClose drops the pending end of session id, and its stored record, because a client watches the session again.
func (a *Agent) cancelClose(ctx context.Context, id string) {
	close := a.pendingClose(id)
	if close == nil || !a.claimClose(id, close) {
		return
	}
	a.forgetClose(ctx, id, close)
}

// watchedAgain cancels the pending end and the vanished-window timer of r's session, because a client attached to it.
func (a *Agent) watchedAgain(r *run) {
	id := r.sessionID()
	stored := a.unorphan(id)
	if a.pendingClose(id) == nil && stored == nil {
		return
	}
	work := func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
		defer cancel()
		if stored != nil {
			a.forgetClose(ctx, id, stored)
		}
		a.cancelClose(ctx, id)
	}
	if !a.aside(work) {
		work()
	}
}

// closedBy runs what ends a session a client closed, after its end is written: the end hooks once, with the client's reason, the reset
// hooks when the client left it for a new session, and the release of the session from memory. It returns what the end hooks said.
func (a *Agent) closedBy(ctx context.Context, id, reason string) []string {
	messages := a.endSession(ctx, id, reason, "")
	if reason == sessions.EndNewSession {
		if session, settings, err := a.stored(ctx, id); err == nil {
			a.hooks.Reset(context.WithoutCancel(ctx), settings, hooks.Reset{Session: hooks.Optional(id), Reason: reason,
				Platform: platformOf(session), Old: hooks.Optional(id)})
		}
	}
	if r := a.here(id); r != nil {
		a.close(r, "")
	}
	return messages
}

// orphanable reports whether r is an interactive client's session whose vanished window should end it: not a subagent's, an editor's
// or a chat app's session, which end their own way. Requires r.mu.
func orphanable(r *run) bool {
	return leftBehind(r.surface) && !r.delegated && r.child == nil && !r.oneshot
}

// keptBesides reports whether something besides the window that left still holds session, so an end nobody asked for is not written:
// a chat it is linked to, a surface other than an interactive client's (a chat app, an editor or a scheduled run took it up
// meanwhile), a subagent's or a one-shot's session, or an automation still active on it, such as a loop or a heartbeat that wakes it
// later. A window watching it is checked by closable.
func (a *Agent) keptBesides(ctx context.Context, session *sessionsv1.Session) bool {
	if session.GetPeer() != nil || !leftBehind(surfaceOf(session)) || session.GetRelation() == sessions.RelationSubagent ||
		session.GetSource() == oneshotSource {
		return true
	}
	if r := a.here(session.GetId()); r != nil {
		r.mu.Lock()
		kept := !orphanable(r)
		r.mu.Unlock()
		if kept {
			return true
		}
	}
	automations, err := a.sessions.Automations(ctx, a.config.In(session.GetProfile()), session.GetId())
	if err != nil {
		// An automation that cannot be read keeps the session, since the end would stop it.
		log.Debug().Str("session", session.GetId()).Err(err).Msg("Could not read the automations of a session nobody closed")
		return true
	}
	return slices.ContainsFunc(automations, func(kept sessions.Automation) bool { return kept.Status == "active" })
}

// armOrphan starts the timer that ends r's session when its last window vanished without closing it and none returns within the
// profile's grace. Requires r.mu.
func (a *Agent) armOrphan(r *run) {
	if !orphanable(r) {
		return
	}
	grace := a.config.In(r.profile).GetDuration(agentconfig.OrphanEndGrace)
	if grace <= 0 {
		return
	}
	a.orphanAfter(r.sessionID(), grace, nil)
}

// orphanAfter ends session id after wait unless a client watches it by then, under close or a fresh orphan close when close is nil.
func (a *Agent) orphanAfter(id string, wait time.Duration, close *viewerClose) {
	a.closes.mu.Lock()
	defer a.closes.mu.Unlock()
	if a.closes.orphans == nil {
		a.closes.orphans = map[string]*orphanTimer{}
	}
	if old := a.closes.orphans[id]; old != nil {
		old.timer.Stop()
		// A stored end replaced by a timer of this server stays with the new timer.
		close = cmp.Or(close, old.close)
	}
	wait = max(wait, 0)
	kept := &orphanTimer{at: time.Now().Add(wait), close: close}
	kept.timer = time.AfterFunc(wait, func() {
		a.aside(func() { a.orphanFired(id, kept) })
	})
	a.closes.orphans[id] = kept
}

// unorphan stops the vanished-window timer of session id and returns the stored end it would have written, or nil.
func (a *Agent) unorphan(id string) *viewerClose {
	a.closes.mu.Lock()
	defer a.closes.mu.Unlock()
	kept := a.closes.orphans[id]
	if kept == nil {
		return nil
	}
	kept.timer.Stop()
	delete(a.closes.orphans, id)
	return kept.close
}

// carryCloses re-keys any in-memory pending close and vanished-window orphan timer from previous to next after compaction.
func (a *Agent) carryCloses(previous, next string) {
	if previous == "" || next == "" || previous == next {
		return
	}
	var movedClose, movedOrphanClose, droppedClose, droppedOrphan *viewerClose
	var rearm *orphanTimer
	a.closes.mu.Lock()
	if close := a.closes.pending[previous]; close != nil {
		delete(a.closes.pending, previous)
		if a.closes.pending[next] == nil {
			a.closes.pending[next] = close
			movedClose = close
		} else {
			droppedClose = close
		}
	}
	for i := range a.closes.queued {
		if a.closes.queued[i].id == previous {
			a.closes.queued[i].id = next
		}
	}
	if kept := a.closes.orphans[previous]; kept != nil {
		kept.timer.Stop()
		delete(a.closes.orphans, previous)
		if a.closes.orphans[next] == nil {
			rearm = kept
			movedOrphanClose = kept.close
		} else {
			droppedOrphan = kept.close
		}
	}
	a.closes.mu.Unlock()
	if rearm != nil {
		a.orphanAfter(next, time.Until(rearm.at), rearm.close)
	}
	if movedClose != nil || movedOrphanClose != nil || droppedClose != nil || droppedOrphan != nil {
		work := func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
			defer cancel()
			if movedClose != nil {
				a.forgetClose(ctx, previous, movedClose)
				a.keepClose(ctx, next, movedClose)
			}
			if droppedClose != nil {
				a.forgetClose(ctx, previous, droppedClose)
			}
			if movedOrphanClose != nil && movedOrphanClose != movedClose {
				a.forgetClose(ctx, previous, movedOrphanClose)
				a.keepClose(ctx, next, movedOrphanClose)
			}
			if droppedOrphan != nil && droppedOrphan != movedClose && droppedOrphan != droppedClose {
				a.forgetClose(ctx, previous, droppedOrphan)
			}
		}
		if !a.aside(work) {
			work()
		}
	}
}

// orphanFired ends session id nobody came back to when its timer kept fires: as a client close would, once its work finished, without
// stopping that work.
func (a *Agent) orphanFired(id string, kept *orphanTimer) {
	a.closes.mu.Lock()
	if a.closes.orphans[id] != kept {
		a.closes.mu.Unlock()
		return
	}
	delete(a.closes.orphans, id)
	a.closes.mu.Unlock()
	close := kept.close
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
	defer cancel()
	store, err := a.store()
	if err != nil {
		return
	}
	session, err := store.Get(ctx, id)
	if err != nil || !a.closable(session) {
		if close != nil && (errors.Is(err, sessions.ErrNotFound) || err == nil && session.GetEnded() != nil) {
			a.forgetClose(ctx, id, close)
		}
		return
	}
	// Only a session whose one holder was the window that left ends: a chat, an editor, a scheduled run or an automation that took it
	// up during the grace keeps it.
	if a.keptBesides(ctx, session) {
		if close != nil {
			a.forgetClose(ctx, id, close)
		}
		return
	}
	if close == nil {
		close = newViewerClose(endOrphaned, time.Time{}, false)
		if !a.pend(id, close) {
			return
		}
		a.keepClose(ctx, id, close)
	} else {
		// The end of a session an earlier server stopped under waits its turn with the other closes of this start.
		close.at = time.Time{}
		if a.pend(id, close) {
			a.queueClose(id, close)
		}
		return
	}
	a.settleClose(ctx, id)
}

// queueClose hands the pending close of session id to the one close worker, which settles the closes queued before it first. A start
// can restore or fire thousands of closes at once. If each settled on its own, their writes would wait on one another for the session
// store while every turn, request and chat reply waited behind them.
func (a *Agent) queueClose(id string, close *viewerClose) {
	a.closes.mu.Lock()
	a.closes.queued = append(a.closes.queued, queuedClose{id: id, close: close})
	start := !a.closes.working
	a.closes.working = true
	a.closes.mu.Unlock()
	if start && !a.aside(a.workCloses) {
		// A stopping agent settles nothing more: each queued close is stored, so the next start takes it up.
		a.closes.mu.Lock()
		a.closes.queued, a.closes.working = nil, false
		a.closes.mu.Unlock()
	}
}

// workCloses settles the queued closes one at a time until none is left or the agent stops. A close cancelled, settled or replaced
// while it waited is skipped. The closes left when the agent stops are stored, so the next start takes them up.
func (a *Agent) workCloses() {
	for {
		a.closes.mu.Lock()
		if len(a.closes.queued) == 0 || a.ctx.Err() != nil {
			a.closes.queued, a.closes.working = nil, false
			a.closes.mu.Unlock()
			return
		}
		next := a.closes.queued[0]
		a.closes.queued = a.closes.queued[1:]
		current := a.closes.pending[next.id] == next.close
		a.closes.mu.Unlock()
		if current {
			a.settleQueued(next.id)
		}
	}
}

// settleQueued settles the pending close of session id for the close worker, within leftWait. A panic ends that close only, so the
// worker goes on with the next.
func (a *Agent) settleQueued(id string) {
	defer spared("ending a session its last client left")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), leftWait)
	defer cancel()
	a.settleClose(ctx, id)
}

// keepOrphans stores, as the server stops, an end for each interactive client's session it held that no client closed, and for each
// session whose vanished-window timer was still running. Each waits for its grace, and at least until restartIdle after its last
// activity, for a client to come back after the restart.
func (a *Agent) keepOrphans(held []*run) {
	ctx, cancel := context.WithTimeout(context.Background(), leftSweep)
	defer cancel()
	now := time.Now()
	due := map[string]time.Time{}
	for _, r := range held {
		r.mu.Lock()
		ok, profile, active := orphanable(r), r.profile, r.life.active
		r.mu.Unlock()
		grace := a.config.In(profile).GetDuration(agentconfig.OrphanEndGrace)
		if !ok || grace <= 0 {
			continue
		}
		due[r.sessionID()] = latest(now.Add(grace), active.Add(restartIdle))
	}
	a.closes.mu.Lock()
	for id, kept := range a.closes.orphans {
		kept.timer.Stop()
		switch {
		case kept.close != nil:
			// Its end is stored already and waits for the same time after the next start.
			delete(due, id)
		case due[id].IsZero():
			// The window vanished before the server stopped, so the end waits only as long as it would have here.
			due[id] = kept.at
		}
	}
	for id, close := range a.closes.pending {
		if close != nil {
			delete(due, id)
		}
	}
	a.closes.orphans = nil
	a.closes.mu.Unlock()
	if len(due) == 0 {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(due)) {
		session, err := store.Get(ctx, id)
		if err != nil || session.GetEnded() != nil || session.GetSource() == acp.Source {
			continue
		}
		a.keepClose(ctx, id, newViewerClose(endRestarted, due[id], false))
	}
}

// latest returns the later of two times.
func latest(x, y time.Time) time.Time {
	if y.After(x) {
		return y
	}
	return x
}

// rearmCloses takes up the ends an earlier server stored: an end that waits for a client to come back is timed again, and any other
// is written once the session's queued work finishes, after the sessions with such work were opened. Stored ends of sessions that
// ended or are gone are removed.
func (a *Agent) rearmCloses(ctx context.Context, store sessions.Store) {
	if _, err := fenced(ctx, store, func(epoch authority.Epoch) (int, error) {
		return store.Runtime().ForgetFinishedViewerCloses(ctx, epoch)
	}); err != nil {
		log.Debug().Err(err).Msg("Could not remove the stored ends of sessions that already ended")
	}
	stored, err := store.Runtime().ViewerCloses(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read the session ends an earlier server left")
		return
	}
	for _, kept := range stored {
		close := viewerCloseOf(kept.Record)
		session, err := store.Get(ctx, kept.Session)
		switch {
		case errors.Is(err, sessions.ErrNotFound) || err == nil && session.GetEnded() != nil:
			a.forgetClose(ctx, kept.Session, close)
			continue
		case err != nil:
			continue
		case !a.closable(session):
			// Another server holds the session, or a client already watches it here.
			continue
		}
		if !close.at.IsZero() {
			a.orphanAfter(kept.Session, time.Until(close.at), close)
			continue
		}
		if a.pend(kept.Session, close) {
			a.queueClose(kept.Session, close)
		}
	}
	a.rearmAbandoned(ctx, store, stored)
}

// abandoner is implemented by a session store that can list the open sessions whose owning process stopped without releasing them,
// by a crash or a kill, so no stop stored an end for them (keepOrphans).
type abandoner interface {
	Abandoned(ctx context.Context) ([]string, error)
}

// rearmAbandoned arms the restart end of each interactive client's session a process that stopped without a clean stop left open, as
// keepOrphans stores it on a clean stop: after the profile's grace, and at least restartIdle after its last activity, unless a client
// comes back, and never for a session something besides its window holds. Sessions with an end stored already are taken up by
// rearmCloses.
func (a *Agent) rearmAbandoned(ctx context.Context, store sessions.Store, stored []authority.StoredClose) {
	abandoned, ok := store.Runtime().(abandoner)
	if !ok {
		return
	}
	ids, err := abandoned.Abandoned(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read the sessions a stopped server left open")
		return
	}
	kept := map[string]bool{}
	for _, close := range stored {
		kept[close.Session] = true
	}
	now := time.Now()
	for _, id := range ids {
		if kept[id] {
			continue
		}
		session, err := store.Get(ctx, id)
		if err != nil || session.GetEnded() != nil || session.GetSource() == acp.Source || !a.closable(session) || a.keptBesides(ctx, session) {
			continue
		}
		grace := a.config.In(session.GetProfile()).GetDuration(agentconfig.OrphanEndGrace)
		if grace <= 0 {
			continue
		}
		due := now.Add(grace)
		if active := session.GetUpdated(); active != nil {
			due = latest(due, active.AsTime().Add(restartIdle))
		}
		close := newViewerClose(endRestarted, due, false)
		a.keepClose(ctx, id, close)
		a.orphanAfter(id, time.Until(due), close)
	}
}
