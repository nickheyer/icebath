package server

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// stoppedTold tells the session its reply was stopped and why. The words are kept with the session's notices like any notice, and
// watchers get them in a TurnStopped event that names the cause, so no client has to recognize a stop by its words. A reply icebath
// stopped by shutting down or restarting says so and what to do next. Kept reports that the turn's ledger claim stays for /continue.
// The words of any other stop are published in English and handed to each watcher in its own language (worded). Requires r.mu.
func (a *Agent) stoppedTold(r *run, cause string, kept bool) {
	stop := &agentv1.TurnStopped{Cause: a.stopCauseOf(cause), Notice: stoppedWords(lang.English())}
	if haltedByIcebath(stop.Cause) {
		stop.Notice = haltedWords(stop.Cause == agentv1.StopCause_STOP_CAUSE_RESTART, r.started != "", kept)
	}
	a.noteAs(r, stop.Notice, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Stopped{Stopped: stop}})
}

// stopCauseOf maps the cause a reply recorded when it was halted to the cause its watchers get. A reply nobody halted that ends while
// icebath stops was stopped by the shutdown or the restart. A stop someone asked for before that keeps its own cause.
func (a *Agent) stopCauseOf(cause string) agentv1.StopCause {
	switch cause {
	case hooks.StopPaused:
		return agentv1.StopCause_STOP_CAUSE_PAUSED
	case hooks.StopShutdown:
		return a.shutdownCause()
	case hooks.StopLeaseLost:
		return agentv1.StopCause_STOP_CAUSE_LEASE_LOST
	case hooks.StopStalled:
		return agentv1.StopCause_STOP_CAUSE_STALLED
	case hooks.StopUnattended:
		return agentv1.StopCause_STOP_CAUSE_UNATTENDED
	case "":
		if a.ctx.Err() != nil {
			return a.shutdownCause()
		}
	}
	return agentv1.StopCause_STOP_CAUSE_ASKED
}

// shutdownCause reports whether icebath is stopping for a restart the runner was told about, or shutting down.
func (a *Agent) shutdownCause() agentv1.StopCause {
	if a.runner != nil && a.runner.Restarts() {
		return agentv1.StopCause_STOP_CAUSE_RESTART
	}
	return agentv1.StopCause_STOP_CAUSE_SHUTDOWN
}

// haltedByIcebath reports whether icebath stopped the reply by shutting down or restarting.
func haltedByIcebath(cause agentv1.StopCause) bool {
	return cause == agentv1.StopCause_STOP_CAUSE_SHUTDOWN || cause == agentv1.StopCause_STOP_CAUSE_RESTART
}

// haltedWords tells people that icebath stopped the reply by shutting down or restarting, and what to do once it is back. An automated
// reply has nobody to send it again, so its words say to check what it already did instead.
func haltedWords(restart, automated, kept bool) string {
	doing := "shutting down"
	if restart {
		doing = "restarting"
	}
	switch {
	case automated:
		return "icebath is " + doing + ", so this automated reply was stopped. Some of its actions may already have run, so check their effects."
	case kept:
		return "icebath is " + doing + ", so the reply was stopped. Send /continue once icebath is back to resume it, or /discard to drop it."
	}
	return "icebath is " + doing + ", so the reply was stopped. Send your message again once icebath is back."
}
