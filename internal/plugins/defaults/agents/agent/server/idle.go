package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// idling is the background summary of a session left idle (compression.idle_compact_after_seconds), guarded by r.mu. Once the
// session has been idle for its policy, its older messages are summarized as a queued job of its own, so the summary is ready when
// the user comes back instead of running in front of their next message.
type idling struct {
	// Timer armed when the session went idle, nil when none is armed.
	timer *time.Timer
	// Bumped on every arm, so a timer that fires after a newer arm does nothing.
	gen uint64
	// True from the moment an idle summary job is taken off the queue until any other job is: each idle stretch is summarized at
	// most once, and a session the summary gates refused is not tried again until it has new activity.
	ran bool
}

// stop disarms the timer.
func (i *idling) stop() {
	if i.timer != nil {
		i.timer.Stop()
		i.timer = nil
	}
	i.gen++
}

// idleArm arms the idle summary timer of r for its policy, after a job that was not an idle summary itself left the session idle.
func (a *Agent) idleArm(r *run) {
	settings := a.settings(r)
	after := settings.GetDuration(contextsconfig.IdleCompact)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.idler.stop()
	if !settings.GetBool(contextsconfig.Enabled) || after <= 0 || r.idler.ran || !idleKind(r) {
		return
	}
	a.idleIn(r, after)
}

// idleIn arms the idle summary timer of r to fire after wait. Requires r.mu.
func (a *Agent) idleIn(r *run, wait time.Duration) {
	r.idler.stop()
	gen := r.idler.gen
	r.idler.timer = time.AfterFunc(wait, func() {
		a.aside(func() { a.idleDue(r, gen) })
	})
}

// idleKind reports whether r is a session a person comes back to: subagents, one-shot runs and single-reply senders never are.
// Requires r.mu.
func idleKind(r *run) bool {
	return r.child == nil && !r.delegated && !r.oneshot && !r.finite.Load()
}

// idleDue runs when the timer of generation gen fires.
func (a *Agent) idleDue(r *run, gen uint64) {
	r.mu.Lock()
	current := r.idler.gen == gen
	if current {
		r.idler.timer = nil
	}
	r.mu.Unlock()
	if current {
		a.idleCheck(r)
	}
}

// idleCheck queues the idle summary of r when the session has been idle for its policy, nothing waits to run, and this idle stretch
// was not handled yet, and reports whether it queued it. When another writer touched the session since the timer was armed, the
// timer is armed again for the rest of the stretch.
func (a *Agent) idleCheck(r *run) bool {
	if !a.holds(r) {
		return false
	}
	settings := a.settings(r)
	after := settings.GetDuration(contextsconfig.IdleCompact)
	if !settings.GetBool(contextsconfig.Enabled) || after <= 0 {
		return false
	}
	store, err := a.store()
	if err != nil {
		return false
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil || session.GetUpdated() == nil {
		return false
	}
	idle := time.Since(session.GetUpdated().AsTime())
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idler.ran || !idleKind(r) || r.busy || r.cx.running || len(r.queue) > 0 || len(r.steering) > 0 {
		return false
	}
	if left := after - idle; left > 0 {
		a.idleIn(r, left)
		return false
	}
	r.idler.stop()
	// The summary runs as a quiet job, so a linked chat shows no typing for it.
	r.push(queued{compact: &compactJob{idle: true}, quiet: true})
	if err := a.kick(r); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not start the idle summary of the session")
		return false
	}
	return true
}

// compactIdle runs a queued idle summary under the session turn. It applies the gates a reply's start applies to an idle session,
// on the stored messages: the policy has passed since the last write, the session is larger than what its last summary left plus
// the summary floor, no summary cooldown holds, and the provider does not keep the session itself. Every refusal and failure is
// quiet, because nobody is waiting for this job, and the next reply's own idle check still runs.
func (a *Agent) compactIdle(ctx context.Context, r *run) error {
	r.mu.Lock()
	waiting := slices.ContainsFunc(r.queue, func(q queued) bool { return q.compact == nil })
	r.mu.Unlock()
	if waiting {
		// Input arrived while the summary waited to run: summarizing now would run in front of it for nothing.
		return nil
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	a.restore(ctx, r)
	settings := a.settings(r)
	after := settings.GetDuration(contextsconfig.IdleCompact)
	if !settings.GetBool(contextsconfig.Enabled) || after <= 0 {
		return nil
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil || session.GetUpdated() == nil {
		return nil
	}
	idle := time.Since(session.GetUpdated().AsTime())
	if idle < after {
		return nil
	}
	instance, route, err := a.current(r)
	if err != nil || route.Model == "" || a.transports.Holds(route) {
		return nil
	}
	aux := a.helpers(r, settings, route)
	env := a.contextEnv(ctx, r, settings, instance, route, aux)
	engine := a.engine(r, env)
	if engine == nil {
		return nil
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil || len(history) < manualMinimum {
		return nil
	}
	tokens := a.weigher(ctx, r, store, settings, route)(history)
	engine.Turn(history)
	status := engine.Status()
	if status.Awaiting || strings.HasPrefix(status.Blocked, "cooldown") {
		return nil
	}
	floor := int(float64(status.Threshold) * status.Target)
	effective := floor
	if status.After > 0 {
		effective = max(effective, status.After+floor)
	}
	if tokens <= effective {
		return nil
	}
	log.Info().Msgf("Background idle compaction: %ds idle >= %ds, ~%s tokens > %s floor (last compaction produced ~%s) (session %s)",
		int(idle.Seconds()), int(after.Seconds()), strs.Thousands(tokens), strs.Thousands(floor), contextsOr(status.After), env.Session)
	if text := engine.Announce("idle", idleStatus(idle, tokens)); text != "" {
		log.Debug().Str("session", env.Session).Msg(text)
	}
	// Nobody waits for this summary, so the session and its chats are told nothing of it: its notices, progress and failures go to
	// the log only. The serve loop lifts the mute when the job ends.
	r.mu.Lock()
	r.muted = true
	r.mu.Unlock()
	if _, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "idle", tokens: tokens}); err != nil && ctx.Err() == nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Background idle compaction failed, so the next reply checks the session again")
	}
	return nil
}
