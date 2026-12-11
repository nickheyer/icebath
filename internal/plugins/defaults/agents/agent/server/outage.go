package server

import (
	"context"
	"errors"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// backlogRecovered tells a session that was told of a store outage that the messages held through it are saved.
const backlogRecovered = "The session database answers again, and the messages it held for this session are saved."

// backlog returns the process's transcript backlog, or nil when the agent runs without a session host.
func (a *Agent) backlog() *sessions.Backlog {
	if a.sessions == nil {
		return nil
	}
	return a.sessions.Backlog()
}

// appendHeld writes message to session id through the transcript backlog, after any rows the backlog holds for the session. During a
// store outage the message waits in the backlog instead of failing the reply: the session is told once, the message is shown without
// a row ID as a diverted one is, and a later write saves it in order. Rows the store refused for good were set aside by the backlog;
// the session is told once and the reply goes on. When compression closed the session meanwhile, the run follows the live
// continuation the rows went to.
func (a *Agent) appendHeld(ctx context.Context, store sessions.Store, r *run, id string, message *sessionsv1.Message) error {
	backlog := a.backlog()
	if backlog == nil {
		return store.Append(ctx, id, message)
	}
	target, err := backlog.Append(ctx, store, id, message)
	return a.backlogged(r, id, target, err)
}

// heldBack writes the rows the transcript backlog holds for session id and reports whether a message must still go through the
// backlog: some rows stay held, so a message sent now through the worker stream would land ahead of them, or the rows went on to a
// compression continuation that the backlog follows.
func (a *Agent) heldBack(store sessions.Store, r *run, id string) bool {
	backlog := a.backlog()
	if backlog == nil {
		return false
	}
	target, err := backlog.Append(a.ctx, store, id)
	if errors.Is(err, sessions.ErrBacklogged) || target != "" && target != id {
		return true
	}
	if err := a.backlogged(r, id, target, err); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Held transcript rows could not be written before the next message")
	}
	return false
}

// backlogged settles a write through the transcript backlog for run r of session id, which the backlog wrote to target, and returns
// the error that must end the reply, if any.
func (a *Agent) backlogged(r *run, id, target string, err error) error {
	switch {
	case errors.Is(err, sessions.ErrBacklogged):
		r.mu.Lock()
		if !r.life.backlogged {
			r.life.backlogged = true
			a.notify(r, "⚠ "+err.Error())
		}
		r.mu.Unlock()
	case errors.Is(err, sessions.ErrNotFound):
		// A deleted session takes no more of the reply; the backlog kept the refused rows in the set-aside folder.
		return err
	case errors.Is(err, sessions.ErrSetAside):
		// The backlog already saved the refused rows to the set-aside folder: the session is told once, as a halted store's diverted
		// rows are, and they are never diverted a second time.
		r.mu.Lock()
		if !r.life.diverted {
			r.life.diverted = true
			a.notify(r, "⚠ "+err.Error())
		}
		r.mu.Unlock()
	case err != nil:
		return err
	default:
		// Every row the outage held is written now, so a later outage is told again.
		r.mu.Lock()
		if r.life.backlogged {
			r.life.backlogged = false
			a.notify(r, backlogRecovered)
		}
		r.mu.Unlock()
	}
	if target != "" && target != id {
		if err := a.moveOnto(a.ctx, r, target); err != nil {
			log.Warn().Str("session", id).Str("continuation", target).Err(err).Msg("Failed to follow the session to its continuation")
		}
	}
	return nil
}

// forgetHeld drops the messages an outage holds for r's session after its transcript was taken back (a retry, rewind, edit, or a
// refused turn removed from the model's history), so none of them lands after the rows that replaced them. A rewrite that keeps the
// rows after its watermark, such as a compaction, keeps the held messages too: they are newer than every row it rewrote.
func (a *Agent) forgetHeld(r *run) {
	if backlog := a.backlog(); backlog != nil {
		backlog.Forget(r.sessionID())
	}
	r.mu.Lock()
	r.life.backlogged = false
	r.mu.Unlock()
}
