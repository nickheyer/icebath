package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// wakesParent reports whether the end of a background unit wakes the agent that delegated it while nobody watches the session, so it can
// dispatch again or tell what failed: a subagent of the unit failed. A stop that was asked for is no failure unless the stall monitor
// stopped the unit (stalled). A unit with no results of its subagents is judged by its own state. A unit whose every subagent waits on
// its automatic resume tells nothing, and one another than the agent started, such as an extension, reports finished work.
func wakesParent(r *record, results []*entry, stalled bool) bool {
	if r.By != "" {
		return false
	}
	statuses := []string{cmp.Or(r.State, "completed")}
	if len(results) > 0 {
		statuses = statuses[:0]
		for _, e := range results {
			status := e.Status
			switch {
			case waitingOnResume(e):
				status = "waiting_to_resume"
			case status == "" && e.Error != "":
				status = "failed"
			case status == "":
				status = "completed"
			}
			statuses = append(statuses, status)
		}
		if !slices.ContainsFunc(statuses, func(status string) bool { return status != "waiting_to_resume" }) {
			return false
		}
	}
	return slices.ContainsFunc(statuses, func(status string) bool {
		return !done(status) && (stalled || status != "interrupted" && status != "cancelled")
	})
}

// resumesParent reports whether the end of a background unit runs as a turn of the agent that delegated it while nobody watches the
// session: the result of work the agent dispatched itself to carry on from, not of work another started, such as an extension.
func resumesParent(r *record) bool {
	return r.By == ""
}

// failureRecovery returns what the agent that delegated is told to do about a subagent that failed for the reason, nothing when the
// reason names no remedy.
func failureRecovery(reason string) []string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	switch {
	case reason == string(provider.ReasonContentPolicy) || reason == string(provider.ErrContentFilter):
		return []string{fmt.Sprintf("This model's provider refused the task (%s). The refusal is deterministic for that model, so do not "+
			"re-dispatch it unchanged: re-dispatch it with delegate_task on a different model, or tell the user it was refused.", reason)}
	case reason != string(agentfailure.Shutdown) && agentfailure.NonRetryable(reason):
		return []string{fmt.Sprintf("This failure (%s) repeats for the same task on the same model and provider, so do not re-dispatch it "+
			"unchanged: re-dispatch it with delegate_task on a different model or provider only if that avoids the cause, otherwise tell the "+
			"user what failed.", reason)}
	}
	return nil
}
