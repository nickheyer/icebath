package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// wakesParent reports whether an unattended background unit should wake its delegating agent to retry or report failure.
// External tasks (r.By != ""), all-waiting auto-resumes, and completed/user-cancelled tasks do not wake unless stalled.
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

// resumesParent reports whether a completed background unit was delegated by the agent itself to continue work asynchronously.
func resumesParent(r *record) bool {
	return r.By == ""
}

// failureRecovery returns remediation guidance for non-retryable or content-policy subagent failures, or nil if none applies.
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
