package dispatch

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Who the dispatcher is on the board: the actor of what it changes and the author of what it writes, whose comments no worker is steered
// with
const dispatcher = "dispatcher"

// Author of the splits the dispatcher starts on its own
const decomposer = "auto-decomposer"

// Skill a worker loads when it reviews the work of a task rather than doing it
const reviewSkill = "sdlc-review"

// Tools of the board a worker always has, whatever its profile turns off
var workerTools = []string{"kanban_show", "kanban_list", "kanban_complete", "kanban_block", "kanban_schedule", "kanban_request_review",
	"kanban_request_changes", "kanban_heartbeat", "kanban_comment", "kanban_attach", "kanban_attach_url", "kanban_attachments",
	"kanban_create", "kanban_unblock", "kanban_link"}

// Text the first turn of a fresh session is sent: the worker context, then the task to work on
func workText(context, id string) string {
	return strings.TrimRight(context, "\n") + "\n\nwork kanban task " + id
}

// What the transcript shows of the first turn of a fresh session
func workDisplay(task board.Task) string {
	return fmt.Sprintf("Work on task %s: %s", task.ID, task.Title)
}

// What the transcript shows of the first turn that goes on in the session an interrupted attempt left
func resumeDisplay(id string) string { return "Go on with task " + id }

// Text the first turn that goes on in the session an interrupted attempt left is sent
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

// Text a turn that goes on in place after the model failed is sent: the attempt of the most, and why the turn before failed
func recoveryText(id, failure string, attempt, most int) string {
	words := recoveryWords(failure, 300)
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

// Words of a failure as a recovery tells them: on one line, at most limit characters, the last of them an ellipsis when it was cut
func recoveryWords(text string, limit int) string {
	text = strings.ReplaceAll(strings.TrimSpace(text), "\n", " ")
	if utf8.RuneCountInString(text) > limit {
		return strs.Head(text, limit-3) + "..."
	}
	return text
}

// Lines logged as a worker goes on in place, and as it no longer may
const (
	recoveringLine = "provider failure on %s, retrying the turn in place (attempt %d/%d) after %ds with session context preserved"
	skippedLine    = "in-place recovery skipped for %s: this worker no longer holds a live run/claim (already settled, reclaimed, or " +
		"unverifiable)"
)

// Note a running reply of a worker is steered with, or the next turn is sent, of the comments people wrote on its task since it last read
// them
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

// Text a goal-mode worker is sent after a turn the judge found not done yet
func continueText(reason string) string {
	return "[Continuing toward this kanban task: judge says it is not done yet]\nReason: " + clipped(reason, 400) + "\n\nTake the next " +
		"concrete step toward completing the task. When the work is genuinely finished, call kanban_complete with a summary. If it is a " +
		"code change that needs same-card review before counting as done, call kanban_request_review with a summary instead. If you are " +
		"blocked and need human input, call kanban_block with a reason. Do not stop without calling one of them."
}

// Text a goal-mode worker is sent once after a turn the judge found done, though the task is still open
func finalizeText(reason string) string {
	return "[The work looks complete, but the task is still open]\nReason: " + clipped(reason, 400) + "\n\nIf the task is genuinely " +
		"done, call kanban_complete now with a short summary of what you did. If it is a code change awaiting same-card review, call " +
		"kanban_request_review with that summary instead. If something still blocks completion, call kanban_block with the reason instead."
}

// Why a goal-mode task is blocked when the judge found its goal can't be reached
func unachievableText(reason string) string {
	return "Goal-mode judge ruled the goal unachievable: " + reason
}

// Why a goal-mode task is blocked when its worker never handed it back after it was asked to, the judge finding the work done
func unfinishedText(reason string) string {
	return "Goal-mode worker's output looked complete but it never called kanban_complete after a finalize nudge (" + reason + ")."
}

// Why a goal-mode task is blocked when its worker took every turn it may take
func exhaustedText(used, most int, reason string) string {
	return fmt.Sprintf("Goal-mode worker exhausted its turn budget (%d/%d) without completing the task. Last judge verdict: %s", used, most,
		clipped(reason, 300))
}

// The text, at most limit characters with a note that it was cut when it was longer
func clipped(text string, limit int) string {
	if text == "" || utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strs.Head(text, limit) + "... [truncated]"
}

// Words of a run that ended clean with no handoff
const violationWords = "worker exited cleanly (rc=0) without kanban_complete, kanban_block " +
	"or kanban_request_review. That is a protocol violation. " +
	"If the prior run already did the work, verify it and " +
	"report it via kanban_complete (or kanban_request_review). " +
	"A run without a terminal kanban call counts as failed no " +
	"matter what it did."

// Most characters of the end of the worker's last reply a crash keeps
const outputLength = 400

// The end of the worker's last reply as a crash keeps it: on one line, its last characters
func lastWords(reply string) string { return strs.Tail(strs.Line(reply), outputLength) }

// The words a crash is settled with, the end of the worker's last reply after them in quotes when it left one
func withOutput(words, output string) string {
	if output == "" {
		return words
	}
	return words + board.LastOutput + `"` + output + `"`
}

// Words of how attempts ended that the dispatcher settles
const (
	deadWords       = "The icebath that ran the task stopped before it ended."
	shutdownWords   = "icebath stopped, so the worker was stopped before its next turn."
	movedWords      = "The profile's folder moved or went, so the worker was stopped."
	reassignedWords = "The task was reassigned to another profile while it was being claimed, so it restarts under that profile."
	exhaustedWords  = "The worker reached its step limit for one reply without finishing the task."
	questionWords   = "The worker asked a question nobody was there to answer: "
)

// Words of a run a user stopped from the list of runs
func stoppedWords(failure string) string { return "Stopped from the list of runs: " + failure }

// Words of a run a user stopped in its own session
func stoppedInSessionWords(failure string) string { return "Stopped in its session: " + failure }

// Words of a run that went past the most a run of its task may take
func timedOutWords(elapsed, limit int64) string {
	return fmt.Sprintf("elapsed %ds > limit %ds", elapsed, limit)
}

// Words of a run the provider limited
func limitedWords(failure string) string {
	return fmt.Sprintf("The provider rate limited requests (%s). The task restarts after the pause.", strings.TrimSuffix(failure, "."))
}

// Words of a run whose provider refused the credential or the model of its profile
func refusedWords(profile, failure, id string) string {
	return fmt.Sprintf("The provider refused the credential or model for the profile %s (%s). Fix the profile in /providers, then "+
		"/kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
}

// Words of a goal-mode run whose judge could not be asked
func judgeWords(failure string) string { return "The goal judge could not be reached: " + failure }

// Words of a run that made no progress for longer than the stale limit, with how long ago its last heartbeat was when it had one
func staleWords(elapsed, age int64, beat bool) string {
	if !beat {
		return fmt.Sprintf("no heartbeat ever after %ds running", elapsed)
	}
	return fmt.Sprintf("no heartbeat for %ds after %ds running", age, elapsed)
}

// Why a turn of a worker is stopped: someone changed its task on the board, it ran on after the worker handed the task back, the run went
// past the most its task may take, or it showed no progress for longer than the stale limit
const (
	changedWhy = "The task changed on the board, so its worker was stopped."
	handedWhy  = "The worker finished its task, so its turn was stopped."
	limitWhy   = "The task exceeded its time limit, so its worker was stopped."
	staleWhy   = "The worker showed no progress for longer than the stale limit, so it was stopped."
)

// Words of a task whose workspace could not be readied
func workspaceWords(err error) string { return "workspace: " + err.Error() }

// Words of a task that loads skills its profile does not have
func skillsWords(missing []string, profile string) string {
	if len(missing) == 1 {
		return fmt.Sprintf("The task loads %s, which the profile %s does not have. Install it on that profile, or take it out of the task.",
			missing[0], profile)
	}
	return fmt.Sprintf("The task loads %s, which the profile %s does not have. Install them on that profile, or take them out of the task.",
		strs.And(missing), profile)
}

// Words of a failure of the dispatcher itself while it ran an attempt
func panicWords(p any) string {
	return fmt.Sprintf("The dispatcher failed while it ran the task: %s", strs.Sentence(fmt.Sprint(p)))
}

// Error of a pass over the board that failed in the dispatcher itself
func failedWords(slug string, p any) error {
	return fmt.Errorf("The pass over the board %s failed in the dispatcher: %s Look at /kanban diagnostics, then /kanban dispatch again.",
		slug, strs.Sentence(fmt.Sprint(p)))
}

// Error of a pass that could not take the lock every icebath passes over the board under
func lockWords(slug string, err error) error {
	return fmt.Errorf("The pass over the board %s could not acquire its lock: %s. Check that icebath can write to the boards folder, the "+
		"Folder under Task board in /settings.", slug, strings.TrimSuffix(err.Error(), "."))
}

// Line logged when a task does not start for nothing runs sessions here
const undrivenLine = "The task %s did not start: nothing runs sessions in this icebath."

// Lines logged as low memory begins to hold back the starts of a board, and as the cap on running tasks that the memory gives changes
const (
	criticalLine = "Memory is almost full, so the board %s does not start tasks until some is freed. Waiting tasks are not dropped."
	elevatedLine = "Memory is low, so the board %s starts one task at a time until some is freed."
	resizedLine  = "The boards now run at most %d tasks at once, not %d, because icebath's memory limit changed."
)

// Lines logged of the splits the dispatcher starts on its own: one that made children, one that left a single task, one that did not
// split
const (
	splitLine  = "kanban auto-decompose [%s]: %s → %d children"
	singleLine = "kanban auto-decompose [%s]: %s → single task (no fanout)"
	skipLine   = "kanban auto-decompose [%s]: %s skipped: %s"
)

// Line logged once of a board whose file can't be opened, the line a board where ready work waits on and on is warned of with, and what
// that line tells of what the last pass held back
const (
	brokenLine = "The board %s can't be opened (%s), so its tasks do not start until its file changes."
	stuckLine  = "The board %s has had tasks ready for %d passes and none started.%s Look at /kanban diagnostics."
	heldLine   = " The last pass held back: %s."
)

// The line a board where ready work waits on and on is warned of with, what the last pass held back in it when it held any back
func stuckText(slug string, passes int, held string) string {
	if held != "" {
		held = fmt.Sprintf(heldLine, held)
	}
	return fmt.Sprintf(stuckLine, slug, passes, held)
}

// Why ready tasks of a profile wait rather than start
const (
	offWait    = "Start tasks is off under Task board in /settings, so ready tasks wait until it is on."
	nobodyWait = "The task has no profile, and no fallback profile takes tasks nobody was given. Give it one with /kanban assign, or pick a " +
		"Fallback profile under Task board in /settings."
	missingWait  = "There is no profile named %s on this computer, so its tasks wait in ready. Give them to another with /kanban assign."
	barredWait   = "The profile %s is not among the Allowed profiles under Task board in /settings, so its tasks wait in ready."
	unservedWait = "No icebath runs the profile %s now, so its tasks wait in ready until one does. Switch a window to it on /profiles, " +
		"and its tasks start there."
)

// Why a profile's folder can't move or go while attempts of it run here
func holdsText(held []*attempt) string {
	first := held[0]
	if len(held) == 1 {
		return fmt.Sprintf("A task board worker is running the task %s on the board %s under the profile. Wait for it to finish, or stop it "+
			"with /kanban --board %s reclaim %s.", first.task.ID, first.slug, first.slug, first.task.ID)
	}
	return fmt.Sprintf("%d task board workers are running tasks under the profile, including %s on the board %s. Wait for them to finish, or "+
		"stop them with /kanban reclaim.", len(held), first.task.ID, first.slug)
}

// Failure of a stop of a profile whose attempts did not end in time
const unstoppedWords = "Task board workers running under the profile did not stop in time. /kanban list --status running shows " +
	"their tasks, and /kanban reclaim stops one."
