package dispatch

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What follows a turn, read from how it ended: the message of the next turn, or false once the attempt is over, settled, blocked or handed
// back. A run that is no longer the task's open run, or that closed with an outcome, was closed by the worker's own handoff or by someone
// else, and is left as it is. A turn that did not start settles as the attempt chose when it was stopped, and as a stop of the run in its
// place when the worker's profile or session is gone. A turn that failed is read by its reason and whether sending it again may work: a
// reason only a user mends blocks the task at once, a failure that may pass is sent again in place unless only time cures it, and what is
// not sent again settles by whether it passes with time
func (a *attempt) after(ran *runner.Run, err error) (message, bool) {
	run, open, readErr := a.store.Current(a.quiet, a.task.ID, a.run.ID)
	if readErr != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Int64("run", a.run.ID).Err(readErr).
			Msg("An attempt's run could not be read after its turn, so the next pass settles the attempt")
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
	// Why the turn failed, in the words of the failure reasons, as the turn's result keeps it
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
		// A turn that took every step it may take settles the task timed out however it ended there, so it is never sent again in place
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

// Whether the provider failed on a limit of its requests or of what may be spent, which only time cures, so the turn is not sent again in
// place
func limited(reason provider.Reason) bool {
	return reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit || reason == provider.ReasonBilling
}

// Whether the provider failed in a way that passes with time: a limit, or a timeout, an overload or an internal error it is expected back
// from. Such a failure says nothing of the task, so it requeues the task after the pause without counting
func passing(reason provider.Reason) bool {
	return limited(reason) || reason.Transient()
}

// Whether the provider failed for a reason only a user mends, which no retry gets past: the credential or the model of the profile was
// refused, the provider's certificate did not verify, or a firewall in front of it blocks the requests. The task is blocked at the first
func parked(reason provider.Reason) bool {
	switch reason {
	case provider.ReasonAuth, provider.ReasonAuthPermanent, provider.ReasonModelNotFound, provider.ReasonEntitlement, provider.ReasonCertificate,
		provider.ReasonUpstreamBlocked:
		return true
	}
	return false
}

// Ending of a run whose turn failed and is not sent again in place, or no more: requeued after the pause and not counted when the failure
// passes with time, otherwise a counted crash with the turn's words
func unrecovered(reply runner.Reply) board.Ending {
	if reason := provider.Reason(reply.Reason); passing(reason) {
		return board.Ending{Outcome: board.OutcomeRateLimited, Error: pausedWords(reason, reply.Failure)}
	}
	return board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true}
}

// Ending of a run whose worker took every step it may take for one reply without finishing the task: timed out and counted, with the steps
// it took against its step limit
func exhausted(reply runner.Reply) board.Ending {
	detail := map[string]any{"budget_exhausted": true}
	if reply.Budget <= 0 {
		return board.Ending{Outcome: board.OutcomeTimedOut, Error: exhaustedWords, Counts: true, Detail: detail}
	}
	detail["budget_used"], detail["budget_max"] = reply.Budget, reply.Budget
	return board.Ending{Outcome: board.OutcomeTimedOut, Error: budgetWords(reply.Budget, reply.Budget), Counts: true, Detail: detail}
}

// Words of a run whose worker took every step it may take for one reply, with the steps it took and its limit
func budgetWords(used, most int) string {
	return fmt.Sprintf("The worker reached its step limit for one reply (%d/%d steps) without finishing the task.", used, most)
}

// Words of a run whose provider failed in a way that passes with time, by its reason
func pausedWords(reason provider.Reason, failure string) string {
	switch reason {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit:
		return limitedWords(failure)
	case provider.ReasonBilling:
		return fmt.Sprintf("The provider's account is out of credit or usage (%s). The task restarts after the pause.",
			strings.TrimSuffix(failure, "."))
	}
	return fmt.Sprintf("The provider kept failing with an error that passes with time (%s). The task restarts after the pause.",
		strings.TrimSuffix(failure, "."))
}

// Words of a run whose provider failed for a reason only a user mends, by its reason
func parkedWords(reason provider.Reason, profile, failure, id string) string {
	switch reason {
	case provider.ReasonCertificate:
		return fmt.Sprintf("The provider's security certificate could not be verified for the profile %s (%s). Check the provider's "+
			"address and this computer's certificates, then /kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
	case provider.ReasonUpstreamBlocked:
		return fmt.Sprintf("A firewall or proxy in front of the provider blocked the requests of the profile %s (%s). Change the profile's "+
			"provider in /providers, then /kanban unblock %s.", profile, strings.TrimSuffix(failure, "."), id)
	}
	return refusedWords(profile, failure, id)
}

// Notes in the task's log how its run closed without the dispatcher: the worker's own handoff, or someone else's change. Nothing for a
// run no longer on the board, whose task went with its log
func (a *attempt) over(run board.Run) {
	switch {
	case run.ID == 0:
	case slices.Contains(board.Handed, run.Outcome):
		a.log("The worker finished the task: " + run.Outcome + ".")
	case run.Outcome != "":
		a.log("The run was closed on the board as " + run.Outcome + ".")
	default:
		a.log("The run is no longer the task's open run.")
	}
}

// Blocks the task for a person with the reason, closing the attempt's run as the worker's own block would. A block the board could not
// write settles the attempt crashed with the reason instead
func (a *attempt) block(reason string) {
	landed, err := a.store.Block(a.quiet, a.task.ID, board.Blocking{Run: a.run.ID, Reason: reason, Kind: board.NeedsInput,
		Actor: dispatcher})
	if err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); refused {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
				Msg("A task was not blocked for human input because its run closed in the meantime")
			return
		}
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A task could not be blocked for a person")
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reason, Counts: true})
		return
	}
	a.log(fmt.Sprintf("Blocked for human input. The task is now %s: %s", landed.Status, reason))
	log.Info().Str("board", a.slug).Str("task", a.task.ID).Str("status", landed.Status).Msg("Blocked a board task for human input")
}

// Most retries in place the setting may give
const maxRecovery = 10

// Waits before each retry in place, the last repeating
var recoveryWaits = []time.Duration{15 * time.Second, 45 * time.Second, 90 * time.Second}

// Goes on in the same session after the model failed, once the wait of the retry passed and the run is still the task's open run; settles
// the attempt once it went on as often as the profile lets it, as a failure that is not sent again in place settles. A failure before any
// session was made starts the first turn again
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
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A retry in place was not noted on its task")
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

// Verdicts of the goal judge as the board records them
const (
	verdictContinue = "continue"
	verdictDone     = "done"
	verdictBlocked  = "blocked"
)

// Asks the goal judge of the reply of a goal-mode turn that ended clean with no handoff: the worker goes on toward the goal, is asked once
// to finish when the judge finds it done, even after the last turn it may take, or the task is blocked for a person when the goal can't be
// reached, the worker does not finish or it took every turn it may take. A judge that can't be asked ends the attempt as a run with no
// handoff would. A run closed while the judge was asked ends it as it is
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
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A goal turn was not noted on its run")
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
		// Work the judge finds done is the worker's to hand back, on the turn after the last it may take too
		a.finalized = true
		return message{text: finalizeText(verdict.Reason)}, true
	case a.turns >= most:
		a.block(exhaustedText(a.turns, most, verdict.Reason))
	default:
		return message{text: continueText(verdict.Reason)}, true
	}
	return message{}, false
}

// Runs in a row ending with no handoff after which a task that names no failure limit of its own is blocked for good
const violationLimit = 3

// Settles a run that ended with no handoff: crashed but not counted, blocking the task for good once as many runs in a row ended so as the
// task's own failure limit, otherwise three
func (a *attempt) violation(words string) {
	streak, err := a.store.Violations(a.quiet, a.task.ID)
	if err != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("The runs for a task that ended without a handoff could not be counted")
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
