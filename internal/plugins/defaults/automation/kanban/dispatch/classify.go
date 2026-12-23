package dispatch

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// after classifies the turn result and returns the next prompt, or false when the attempt is complete or settled.
func (a *attempt) after(ran *runner.Run, err error) (message, bool) {
	run, open, readErr := a.store.Current(a.quiet, a.task.ID, a.run.ID)
	if readErr != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Int64("run", a.run.ID).Err(readErr).
			Msg("Failed to read attempt run after turn, deferring settlement to next pass")
		return message{}, false
	}
	if !open || run.Outcome != "" {
		a.over(run)
		return message{}, false
	}
	var reply runner.Reply
	if ran != nil {
		reply = ran.Reply
	}
	// Normalized failure reason from the provider reply.
	reason := provider.Reason(reply.Reason)
	a.mu.Lock()
	if text := strings.TrimSpace(reply.Text); text != "" {
		a.output = text
	}
	chosen, questions := a.chosen, slices.Clone(a.questions)
	a.mu.Unlock()
	switch {
	case errors.Is(err, runner.ErrStopping):
		a.settle(board.Ending{Outcome: board.OutcomeInterrupted, Error: err.Error()})
	case err != nil && chosen != nil:
		a.settle(*chosen)
	case refusedSender(err):
		// Returns the task to wait for its sender without counting this as a worker failure.
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: err.Error()})
	case errors.Is(err, runner.ErrNoDriver):
		log.Warn().Str("board", a.slug).Msgf(undrivenLine, a.task.ID)
		a.settle(board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Infrastructure: true,
			Metadata: map[string]any{"infrastructure": true}})
	case err != nil && a.vanished():
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: err.Error()})
	case err != nil:
		a.settle(board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Counts: true})
	case reply.Halt == runner.HaltShutdown, reply.Halt == runner.HaltPaused:
		a.settle(board.Ending{Outcome: board.OutcomeInterrupted, Error: reply.Failure})
	case reply.Halt == runner.HaltProfile, reply.Halt == runner.HaltSession:
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: reply.Failure})
	case reply.Halt == runner.HaltAsked && chosen != nil:
		a.settle(*chosen)
	case reply.Halt == runner.HaltAsked:
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: stoppedWords(reply.Failure), Detail: map[string]any{"manual": true}})
	case reply.Halt == runner.HaltLimit:
		a.settle(a.timedOut())
	case reply.Halt == runner.HaltIdle:
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true})
	case reply.Exhausted:
		// Settle turns that exhaust their per-reply step budget as timed out rather than retrying in place.
		a.settle(exhausted(reply))
	case reply.Waiting && len(questions) > 0:
		a.block(questionWords + strings.Join(questions, "\n"))
	case reply.Waiting:
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true})
	case reply.Stopped && a.dispatcher.host.Context().Err() != nil:
		a.settle(board.Ending{Outcome: board.OutcomeInterrupted, Error: reply.Failure})
	case reply.Stopped:
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: stoppedInSessionWords(reply.Failure),
			Detail: map[string]any{"manual": true}})
	case reply.Failure != "" && parked(reason):
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: parkedWords(reason, a.task.Assignee, reply.Failure, a.task.ID), Counts: true,
			Trip: true, Detail: map[string]any{"terminal_provider": true}})
	case reply.Failure != "" && reply.Retryable && !limited(reason):
		return a.retry(reply)
	case reply.Failure != "":
		a.settle(unrecovered(reply))
	case a.task.Goal:
		return a.judge(reply)
	default:
		a.violation(violationWords)
	}
	return message{}, false
}

// limited reports whether the provider failed on a rate or billing limit that requires a cooldown rather than an immediate retry.
func limited(reason provider.Reason) bool {
	return reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit || reason == provider.ReasonBilling
}

// passing reports whether the provider failure is transient and should requeue the task without counting toward failure limits.
func passing(reason provider.Reason) bool {
	return limited(reason) || reason.Transient()
}

// parked reports whether the provider failed for a configuration or access error that requires user intervention.
func parked(reason provider.Reason) bool {
	switch reason {
	case provider.ReasonAuth, provider.ReasonAuthPermanent, provider.ReasonModelNotFound, provider.ReasonEntitlement, provider.ReasonCertificate,
		provider.ReasonUpstreamBlocked:
		return true
	}
	return false
}

// unrecovered produces the final ending for a failed turn that will not be retried in place.
func unrecovered(reply runner.Reply) board.Ending {
	if reason := provider.Reason(reply.Reason); passing(reason) {
		return board.Ending{Outcome: board.OutcomeRateLimited, Error: pausedWords(reason, reply.Failure)}
	}
	return board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true}
}

// exhausted produces a counted timeout ending when a worker hits its step budget without handing off the task.
func exhausted(reply runner.Reply) board.Ending {
	detail := map[string]any{"budget_exhausted": true}
	if reply.Budget <= 0 {
		return board.Ending{Outcome: board.OutcomeTimedOut, Error: exhaustedWords, Counts: true, Detail: detail}
	}
	detail["budget_used"], detail["budget_max"] = reply.Budget, reply.Budget
	return board.Ending{Outcome: board.OutcomeTimedOut, Error: budgetWords(reply.Budget, reply.Budget), Counts: true, Detail: detail}
}

// budgetWords formats the error message for a turn that hit its step limit.
func budgetWords(used, most int) string {
	return fmt.Sprintf("The worker reached its step limit for one reply (%d/%d steps) without finishing the task.", used, most)
}

// pausedWords formats the retry message for a transient or rate-limited provider failure.
func pausedWords(reason provider.Reason, failure string) string {
	switch reason {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit:
		return limitedWords(failure)
	case provider.ReasonBilling:
		return fmt.Sprintf("The provider account is out of credit or usage (%s). The task will restart after a pause.",
			strings.TrimSuffix(failure, "."))
	}
	return fmt.Sprintf("The provider returned a transient error (%s). The task will restart after a pause.",
		strings.TrimSuffix(failure, "."))
}

// parkedWords formats the blocking error message for provider errors that require user action.
func parkedWords(reason provider.Reason, profile, failure, id string) string {
	switch reason {
	case provider.ReasonCertificate:
		return fmt.Sprintf("The provider TLS certificate failed verification for profile %s (%s). Check the provider URL and local "+
			"certificates, then run /kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
	case provider.ReasonUpstreamBlocked:
		return fmt.Sprintf("A firewall or proxy blocked provider requests for profile %s (%s). Change the profile provider in "+
			"/providers, then run /kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
	}
	return refusedWords(profile, failure, id)
}

// over logs how a run closed externally without dispatcher settlement.
func (a *attempt) over(run board.Run) {
	switch {
	case run.ID == 0:
	case slices.Contains(board.Handed, run.Outcome):
		a.log("The worker finished the task: " + run.Outcome + ".")
	case run.Outcome != "":
		a.log("The run closed on the board with outcome " + run.Outcome + ".")
	default:
		a.log("The run is no longer the task's open run.")
	}
}

// block blocks the task for human input, or settles it as crashed if the board rejects the block.
func (a *attempt) block(reason string) {
	landed, err := a.store.Block(a.quiet, a.task.ID, board.Blocking{Run: a.run.ID, Reason: reason, Kind: board.NeedsInput,
		Actor: dispatcher})
	if err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); refused {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
				Msg("Skipped blocking task for human input because its run already closed")
			return
		}
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to block task for human input")
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reason, Counts: true})
		return
	}
	a.log(fmt.Sprintf("Blocked for human input. The task is now %s: %s", landed.Status, reason))
	log.Info().Str("board", a.slug).Str("task", a.task.ID).Str("status", landed.Status).Msg("Blocked board task for human input")
}

// Maximum in-place recovery retries permitted per attempt.
const maxRecovery = 10

// Backoff delays between in-place retries. The final value repeats.
var recoveryWaits = []time.Duration{15 * time.Second, 45 * time.Second, 90 * time.Second}

// retry schedules an in-place retry in the existing session after a transient provider error, or settles once retries are exhausted.
func (a *attempt) retry(reply runner.Reply) (message, bool) {
	if _, stopped := a.halted(); stopped {
		return message{}, true
	}
	most := min(max(a.config.GetInt(kanbanconfig.Recovery), 0), maxRecovery)
	if a.retries >= most {
		a.settle(unrecovered(reply))
		return message{}, false
	}
	a.retries++
	wait := recoveryWaits[min(a.retries, len(recoveryWaits))-1]
	seconds := int64(wait / time.Second)
	line := fmt.Sprintf(recoveringLine, a.task.ID, a.retries, most, seconds)
	log.Warn().Str("board", a.slug).Msg(line)
	a.log(line)
	if err := a.store.Note(a.quiet, a.task.ID, a.run.ID, board.EventRecovered, map[string]any{"attempt": a.retries, "of": most,
		"wait_seconds": seconds}, false); err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to record in-place retry event")
	}
	if !a.sleep(wait) {
		return message{}, true
	}
	if run, open, err := a.store.Current(a.quiet, a.task.ID, a.run.ID); err != nil || !open || run.Outcome != "" {
		line := fmt.Sprintf(skippedLine, a.task.ID)
		log.Warn().Str("board", a.slug).Msg(line)
		a.log(line)
		return message{}, false
	}
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	if session == "" {
		return a.first, true
	}
	return message{text: recoveryText(a.task.ID, cmp.Or(reply.Failure, reply.Text), a.retries, most)}, true
}

// Goal-judge verdict strings recorded on the board.
const (
	verdictContinue = "continue"
	verdictDone     = "done"
	verdictBlocked  = "blocked"
)

// judge evaluates a clean goal-mode turn with the goal judge and returns a continuation prompt or terminates the attempt.
func (a *attempt) judge(reply runner.Reply) (message, bool) {
	if _, stopped := a.halted(); stopped {
		return message{}, true
	}
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	verdict, err := a.dispatcher.host.Judge(a.ctx, a.config, session, a.task.Title+"\n\n"+a.task.Body, reply.Text)
	if err != nil {
		if a.ctx.Err() != nil {
			return message{}, true
		}
		a.violation(judgeWords(err.Error()))
		return message{}, false
	}
	said := verdictContinue
	switch {
	case verdict.Blocked:
		said = verdictBlocked
	case verdict.Done:
		said = verdictDone
	}
	if err := a.store.Turned(a.quiet, a.task.ID, a.run.ID, said, verdict.Reason); err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); refused || errors.Is(err, board.ErrNoTask) {
			run, _, readErr := a.store.Current(a.quiet, a.task.ID, a.run.ID)
			if readErr == nil {
				a.over(run)
			}
			return message{}, false
		}
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to record goal turn on run")
	}
	a.turns++
	most := a.within.Turns
	a.log(fmt.Sprintf("Goal turn %d/%d judged %s: %s", a.turns, most, said, verdict.Reason))
	switch {
	case verdict.Blocked:
		a.block(unachievableText(verdict.Reason))
	case verdict.Done && a.finalized:
		a.block(unfinishedText(verdict.Reason))
	case verdict.Done:
		// Give the worker one final turn to call kanban_complete even if it reached the turn limit.
		a.finalized = true
		return message{text: finalizeText(verdict.Reason)}, true
	case a.turns >= most:
		a.block(exhaustedText(a.turns, most, verdict.Reason))
	default:
		return message{text: continueText(verdict.Reason)}, true
	}
	return message{}, false
}

// Default consecutive protocol-violation limit before tripping a task.
const violationLimit = 3

// violation settles a run that exited without a handoff tool call, tripping the task after consecutive violations reach the limit.
func (a *attempt) violation(words string) {
	streak, err := a.store.Violations(a.quiet, a.task.ID)
	if err != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("Failed to count consecutive protocol violations for task")
	}
	streak++
	most := a.task.MaxRetries
	if most <= 0 {
		most = violationLimit
	}
	a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: words, Trip: err == nil && streak >= most,
		Metadata: map[string]any{"protocol_violation": true}, Detail: map[string]any{"protocol_violations": streak,
			"protocol_violation_limit": most}})
}

// refusedSender reports whether err ended a turn that was not sent because the task's chat sender may no longer write in their chat.
func refusedSender(err error) bool {
	_, refused := errors.AsType[*senderRefused](err)
	return refused
}
