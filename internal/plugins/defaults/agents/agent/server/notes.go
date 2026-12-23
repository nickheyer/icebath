package server

import (
	"cmp"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// A background result for a local session that nobody watches is written into its history as a note, which the next turn reads, and
// starts no model call: with nobody there, a turn over a watch match or a diagnostic only spends a request. A result the session
// carries on from runs as its turn even then, since a viewer going away (a laptop asleep, a dropped connection) is not the user ending
// the work: a background process's exit whatever its exit code, and a delegation the agent dispatched to carry on with. A failed
// delegation wakes the session too, but at most unattendedWakes times in a row while nobody watches, so a parent that dispatches into
// the same failure again cannot wake itself forever. Past the limit its failures are notes until someone watches or the user sends
// something. A session the user closed keeps every result as a note. Chat sessions get every result as a turn, which is how it reaches
// the chat, unless the chat moved past the session (detached.go), and so does a local session a chat follows.

// unattendedWakes caps the failed-delegation wakes one session runs in a row while nobody watches it.
const unattendedWakes = 3

// beheld reports whether someone sees r's results as they arrive: a client attached to the session, or a chat that follows it and
// receives its turns. Requires r.mu.
func (r *run) beheld() bool {
	return len(r.life.clients) > 0 || r.chatted()
}

// noteUnviewed writes q, a notice taken off r's queue to start a turn, into the session as a note when nobody watches it and nothing
// carries on from it, and reports whether it did. A note that cannot be written runs as the turn it was. Requires r.mu unlocked.
func (a *Agent) noteUnviewed(r *run, q queued) bool {
	// Someone watching sees every notice run as its turn, and the failed-delegation wakes count afresh.
	r.mu.Lock()
	watched := r.beheld()
	if watched {
		r.unwatchedWakes = 0
	}
	r.mu.Unlock()
	if watched {
		return false
	}
	// Only a background result is ever a note: a process's exit, a delegation's result, a watch match or a process warning, each
	// named by its producer's kind. A process heartbeat asks the agent to look at a process that still runs, and any other notice,
	// one whose producer named no kind included, asked for a turn, so each runs as that turn.
	switch q.kind {
	case noticeCompletion, noticeDelegation, noticeInternal:
	default:
		return false
	}
	store, err := a.store()
	if err != nil {
		return false
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil || !tools.Local(surfaceOf(session)) && !a.movedPast(a.ctx, store, session) {
		return false
	}
	closed := a.closedByUser(session)
	r.mu.Lock()
	if r.beheld() {
		// Someone began watching while the session was read: recoveries count afresh and the result runs as its turn.
		r.unwatchedWakes = 0
		r.mu.Unlock()
		return false
	}
	switch {
	case closed:
	case q.wakes && r.unwatchedWakes < unattendedWakes:
		r.unwatchedWakes++
		r.mu.Unlock()
		return false
	case q.resumes && !q.wakes:
		r.mu.Unlock()
		return false
	}
	r.mu.Unlock()
	if !a.writeNote(r, store, session, q) {
		return false
	}
	a.settleAdmission(r, q.admission)
	log.Debug().Str("session", session.GetId()).Str("kind", q.kind).Msg("Kept a background result as a note because nobody watches the session")
	return true
}

// closedByUser reports whether the user ended session's work: a close they asked for still waits for the work running in it, or the
// session ended for a reason a resume does not undo. A window that vanished (an orphan reap, at once or after a restart) and a
// compression that moved the session onto its continuation are not the user's doing, so a result the session carries on from still
// runs there as a turn, which opens the session again.
func (a *Agent) closedByUser(session *sessionsv1.Session) bool {
	if close := a.pendingClose(session.GetId()); close != nil && !unasked(close.reason) {
		return true
	}
	reason := session.GetEndReason()
	return session.GetEnded() != nil && reason != sessions.EndCompression && !unasked(reason)
}

// writeNote appends q to the session's history as a note the next turn reads and publishes it, as the turn's own row would be shown:
// a finished process or delegation as its card with the producer's line, anything else hidden with its title kept as a notice. A
// delegation result is keyed by its delivery, so a retry never writes it twice, and its delivery is marked done.
func (a *Agent) writeNote(r *run, store sessions.Store, session *sessionsv1.Session, q queued) bool {
	id := session.GetId()
	var key string
	var err error
	if q.owed != "" {
		key, err = sessions.DeliveryKey(q.owed, q.deliveryNote())
	} else {
		key, err = sessions.CompletionKey(strs.Random(16))
	}
	if err != nil {
		return false
	}
	note := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: cmp.Or(q.display, q.text), Display: "hidden", DataUse: q.dataUse}
	if q.diagnostic {
		note.Category = diagnosticRow
	}
	settings := a.settings(r)
	titled := q.title != "" && !(q.diagnostic && a.quiet(settings, session))
	carded := titled && (q.kind == noticeCompletion || q.kind == noticeDelegation)
	if carded {
		note.Display, note.Shown = noticeDisplay(q.kind, q.title), q.title
	}
	r.writing.Lock()
	row, stored, err := store.AppendOnce(a.ctx, id, key, note)
	if err == nil && stored {
		r.mu.Lock()
		r.shown = max(r.shown, note.GetId())
		r.publish(messageEvent(a.showMessage(settings, note)))
		r.mu.Unlock()
	}
	r.writing.Unlock()
	if err != nil {
		log.Info().Str("session", id).Err(err).Msg("Could not keep a background result as a note, so it runs as a turn")
		return false
	}
	if titled && !carded && stored {
		if err := store.Note(a.ctx, id, row, q.title); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("Could not store the title of a background result kept as a note")
		}
	}
	for _, delegation := range q.delegations() {
		a.async.told(delegation)
	}
	return true
}
