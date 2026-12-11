package dispatch

import (
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Actor and comment author used by the dispatcher; comments from this author do not steer workers.
const dispatcher = "dispatcher"

// Author recorded for automatic triage decompositions started by the dispatcher.
const decomposer = "auto-decomposer"

// Skill injected automatically when dispatching tasks in the review lane.
const reviewSkill = "sdlc-review"

// Board tools always enabled for workers regardless of profile tool exclusions.
var workerTools = []string{"kanban_show", "kanban_list", "kanban_complete", "kanban_block", "kanban_schedule", "kanban_request_review",
	"kanban_request_changes", "kanban_heartbeat", "kanban_comment", "kanban_attach", "kanban_attach_url", "kanban_attachments",
	"kanban_create", "kanban_unblock", "kanban_link"}

// workText builds the initial prompt for a fresh worker session.
func workText(context, id string) string {
	return strings.TrimRight(context, "\n") + "\n\nwork kanban task " + id
}

// workDisplay formats the transcript label for a fresh worker session's first turn.
func workDisplay(task board.Task) string {
	return fmt.Sprintf("Work on task %s: %s", task.ID, task.Title)
}

// resumeDisplay formats the transcript label when resuming an interrupted attempt's session.
func resumeDisplay(id string) string { return "Continue task " + id }

// resumeText builds the continuation prompt for an interrupted worker session.
func resumeText(id string) string {
	return "[System: icebath stopped while you were working on task `" + id + "`, and this is the SAME session, with your full " +
		"context. The task is still `running`. Do NOT start over.\n\n" +
		"Do this immediately:\n" +
		"1. If you were in the middle of a tool call, re-check the on-disk state of whatever it was changing (the action may not have " +
		"finished).\n" +
		"2. Continue the task from where it stopped and finish any remaining deliverable.\n" +
		"3. End with a terminal `kanban_complete(summary=..., artifacts=[...])` if the work is done, or `kanban_block(reason=...)` if you " +
		"are blocked.]"
}

// recoveryText builds the in-place retry prompt after a transient provider failure.
func recoveryText(id, failure string, attempt, most int) string {
	words := recoveryWords(failure)
	if words == "" {
		words = "provider stream failure"
	}
	return "[System: the previous turn ended UNFINISHED: the API call failed after " +
		fmt.Sprintf("all retries and the turn was interrupted (recovery attempt %d/%d). ", attempt, most) +
		fmt.Sprintf("Error: %s.\n\n", words) +
		fmt.Sprintf("Task `%s` is still `running`. This is the SAME session, with your full ", id) +
		"context. Nothing you already read, wrote, or computed is lost. Do NOT start over.\n\n" +
		"Do this immediately:\n" +
		"1. If the interrupted turn was mid tool-call, re-check the on-disk state of " +
		"whatever it was writing before continuing (the action may not have executed).\n" +
		"2. Continue the task from where it stopped and finish any remaining deliverable.\n" +
		"3. End with a terminal `kanban_complete(summary=..., artifacts=[...])` if the work " +
		"is done, or `kanban_block(reason=...)` if you are blocked.]"
}

// recoveryWords flattens a failure message onto a single line for recovery prompts.
func recoveryWords(text string) string {
	return strings.ReplaceAll(strings.TrimSpace(text), "\n", " ")
}

// Log messages for in-place turn recovery attempts.
const (
	recoveringLine = "provider failure on %s, retrying the turn in place (attempt %d/%d) after %ds with session context preserved"
	skippedLine    = "in-place recovery skipped for %s: this worker no longer holds a live run/claim (already settled, reclaimed, or " +
		"unverifiable)"
)

// notesText formats unread task comments for steering or next-turn injection.
func notesText(comments []board.Comment) string {
	lines := make([]string, 0, len(comments))
	for _, comment := range comments {
		author := comment.Author
		if author == "" {
			author = "operator"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", author, strings.TrimSpace(comment.Body)))
	}
	plural := ""
	if len(lines) > 1 {
		plural = "s"
	}
	return "New note" + plural + " on your kanban task from the operator (delivered mid-run). " +
		"Take it into account for the work you're doing right now:\n" + strings.Join(lines, "\n")
}

// continueText prompts a goal-mode worker to take another step after the judge rejects completion.
func continueText(reason string) string {
	return "[Continuing toward this kanban task: judge reports it is not done yet]\nReason: " + reason + "\n\nTake the next " +
		"concrete step toward completing the task. When the work is genuinely finished, call kanban_complete with a summary. If it is a " +
		"code change that needs same-card review before counting as done, call kanban_request_review with a summary instead. If you are " +
		"blocked and need human input, call kanban_block with a reason. Do not stop without calling one of them."
}

// finalizeText prompts a goal-mode worker to submit a terminal board call after the judge considers the work complete.
func finalizeText(reason string) string {
	return "[The work looks complete, but the task is still open]\nReason: " + reason + "\n\nIf the task is genuinely " +
		"done, call kanban_complete now with a short summary of what you did. If it is a code change awaiting same-card review, call " +
		"kanban_request_review with that summary instead. If something still blocks completion, call kanban_block with the reason instead."
}

// unachievableText formats the block reason when the goal judge determines the goal cannot be met.
func unachievableText(reason string) string {
	return "Goal-mode judge ruled the goal unachievable: " + reason
}

// unfinishedText formats the block reason when a worker fails to call kanban_complete after a finalize prompt.
func unfinishedText(reason string) string {
	return "Goal-mode worker's output looked complete but it never called kanban_complete after a finalize nudge (" + reason + ")."
}

// exhaustedText formats the block reason when a goal-mode worker exceeds its turn budget.
func exhaustedText(used, most int, reason string) string {
	return fmt.Sprintf("Goal-mode worker exhausted its turn budget (%d/%d) without completing the task. Last judge verdict: %s", used, most,
		reason)
}

// Error text recorded when a worker exits cleanly without calling a terminal kanban tool.
const violationWords = "worker exited cleanly (rc=0) without kanban_complete, kanban_block " +
	"or kanban_request_review. That is a protocol violation. " +
	"If the prior run already did the work, verify it and " +
	"report it via kanban_complete (or kanban_request_review). " +
	"A run without a terminal kanban call counts as failed no " +
	"matter what it did."

// lastWords flattens the worker's final reply onto one line for crash records.
func lastWords(reply string) string { return strs.Line(reply) }

// withOutput appends the worker's quoted final reply to a crash message when available.
func withOutput(words, output string) string {
	if output == "" {
		return words
	}
	return words + board.LastOutput + `"` + output + `"`
}

// Settlement error messages for dispatcher-terminated attempts.
const (
	deadWords       = "The icebath instance running this task stopped before completion."
	shutdownWords   = "icebath stopped, so the worker was halted before its next turn."
	movedWords      = "The worker was stopped because its profile directory moved or was removed."
	reassignedWords = "The task was reassigned to another profile during claim and will restart under that profile."
	exhaustedWords  = "The worker reached its step limit for one reply without finishing the task."
	questionWords   = "The worker asked an interactive question in headless mode: "
)

// stoppedWords formats the error message for a run canceled from the runs list.
func stoppedWords(failure string) string { return "Stopped from the runs list: " + failure }

// stoppedInSessionWords formats the error message for a run stopped directly in its session.
func stoppedInSessionWords(failure string) string { return "Stopped in session: " + failure }

// lapsedWords explains the release of a hand-claimed run whose lease ran out without a heartbeat or a handoff.
func lapsedWords(run board.Run) string {
	holder := strings.TrimPrefix(run.Claim, board.HandClaim)
	if at := strings.LastIndex(holder, "@"); at > 0 {
		holder = holder[:at]
	}
	return fmt.Sprintf("The claim %s took by hand lapsed at %s without a heartbeat or a handoff, so the task went back to the queue.", holder,
		run.Expires.Local().Format(time.DateTime))
}

// heartbeatOf returns the run's last heartbeat as Unix seconds, or nil when it never sent one.
func heartbeatOf(run board.Run) any {
	if run.Heartbeat.IsZero() {
		return nil
	}
	return run.Heartbeat.Unix()
}

// timedOutWords formats the elapsed and limit durations for a timed-out run.
func timedOutWords(elapsed, limit int64) string {
	return fmt.Sprintf("elapsed %ds > limit %ds", elapsed, limit)
}

// limitedWords formats the error message for a rate-limited provider failure.
func limitedWords(failure string) string {
	return fmt.Sprintf("The provider rate-limited requests (%s). The task will restart after a pause.", strings.TrimSuffix(failure, "."))
}

// refusedWords formats the blocking error message for a rejected credential or model.
func refusedWords(profile, failure, id string) string {
	return fmt.Sprintf("The provider refused the credential or model for profile %s (%s). Fix the profile in /providers, then run "+
		"/kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
}

// judgeWords formats the error message when the goal judge call fails.
func judgeWords(failure string) string { return "The goal judge could not be reached: " + failure }

// staleWords formats the inactivity details for a stale run.
func staleWords(elapsed, age int64, beat bool) string {
	if !beat {
		return fmt.Sprintf("no heartbeat after %ds running", elapsed)
	}
	return fmt.Sprintf("no heartbeat for %ds after %ds running", age, elapsed)
}

// Cancellation reasons sent to the runner host when stopping an active worker turn.
const (
	changedWhy = "The task changed on the board, so its worker was stopped."
	handedWhy  = "The worker finished its task, so its turn was stopped."
	limitWhy   = "The task exceeded its time limit, so its worker was stopped."
	staleWhy   = "The worker showed no progress past the stale timeout, so it was stopped."
)

// workspaceWords prefixes workspace preparation errors.
func workspaceWords(err error) string { return "workspace: " + err.Error() }

// skillsWords formats the error message when required task skills are not installed on the assignee profile.
func skillsWords(missing []string, profile string) string {
	if len(missing) == 1 {
		return fmt.Sprintf("The task requires skill %s, which is missing from profile %s. Install it on that profile or remove it from the task.",
			missing[0], profile)
	}
	return fmt.Sprintf("The task requires skills %s, which are missing from profile %s. Install them on that profile or remove them from the task.",
		strs.And(missing), profile)
}

// panicWords formats a dispatcher panic encountered during an attempt.
func panicWords(p any) string {
	return fmt.Sprintf("The dispatcher panicked while running the task: %s", strs.Sentence(fmt.Sprint(p)))
}

// failedWords formats a panic error encountered during a board dispatch pass.
func failedWords(slug string, p any) error {
	return fmt.Errorf("The dispatch pass for board %s failed: %s Check /kanban diagnostics, then run /kanban dispatch.",
		slug, strs.Sentence(fmt.Sprint(p)))
}

// lockWords formats an error acquiring the board pass lock.
func lockWords(slug string, err error) error {
	return fmt.Errorf("The dispatch pass for board %s could not acquire its lock: %s. Check that icebath can write to the boards directory "+
		"(Folder under Task board in /settings).", slug, strings.TrimSuffix(err.Error(), "."))
}

// Log line emitted when no session runner driver is available.
const undrivenLine = "Task %s did not start: no session driver is running in this icebath instance."

// Log messages for memory pressure throttling and concurrency limit changes.
const (
	criticalLine = "Memory is nearly full, so the board %s does not start tasks until memory frees up. Waiting tasks are not dropped."
	elevatedLine = "Memory is low, so the board %s starts one task at a time until memory frees up."
	resizedLine  = "Boards now run at most %d tasks at once, not %d, because the process memory limit changed."
)

// Log lines for background triage auto-decomposition.
const (
	splitLine  = "kanban auto-decompose [%s]: %s → %d children"
	singleLine = "kanban auto-decompose [%s]: %s → single task (no fanout)"
	skipLine   = "kanban auto-decompose [%s]: %s skipped: %s"
)

// Log and warning lines for unreadable or stalled boards.
const (
	brokenLine = "Board %s could not be opened (%s). Dispatch is skipped until its file changes."
	stuckLine  = "Board %s has had ready tasks for %d passes with no tasks started.%s Check /kanban diagnostics."
	heldLine   = " Last pass held back: %s."
)

// stuckText formats the stalled-board warning with optional hold-back details.
func stuckText(slug string, passes int, held string) string {
	if held != "" {
		held = fmt.Sprintf(heldLine, held)
	}
	return fmt.Sprintf(stuckLine, slug, passes, held)
}

// User-facing reasons explaining why ready tasks are waiting instead of starting.
const (
	offWait    = "Start tasks is disabled under Task board in /settings, so ready tasks wait until enabled."
	nobodyWait = "The task is unassigned and no fallback profile is configured. Assign a profile with /kanban assign, or set a " +
		"Fallback profile under Task board in /settings."
	missingWait  = "Profile %s does not exist locally, so its tasks wait in ready. Reassign them with /kanban assign."
	barredWait   = "Profile %s is not in Allowed profiles under Task board in /settings, so its tasks wait in ready."
	unservedWait = "No running icebath instance serves profile %s, so its tasks wait in ready. Switch a window to that profile on /profiles " +
		"to start them."
)

// holdsText explains why active workers prevent moving or deleting a profile directory.
func holdsText(held []*attempt) string {
	first := held[0]
	if len(held) == 1 {
		return fmt.Sprintf("A task board worker is running task %s on board %s under this profile. Wait for it to finish, or stop it "+
			"with /kanban --board %s reclaim %s.", first.task.ID, first.slug, first.slug, first.task.ID)
	}
	return fmt.Sprintf("%d task board workers are running under this profile, including %s on board %s. Wait for them to finish, or "+
		"stop them with /kanban reclaim.", len(held), first.task.ID, first.slug)
}

// Error returned when active board workers do not stop before stopWait expires.
const unstoppedWords = "Task board workers under this profile did not stop in time. Run /kanban list --status running to view " +
	"them, or /kanban reclaim to stop a worker."
