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
// place when the worker's profile or session is gone
func (a *attempt) after(ran *runner.Run, err error) (message, bool) {
	run, open, readErr := a.store.Current(a.quiet, a.task.ID, a.run.ID)
	if readErr != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Int64("run", a.run.ID).Err(readErr).
			Msg("The run of an attempt could not be read after its turn, so the attempt is let go for the next pass to settle")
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
	case reply.Waiting && len(questions) > 0:
		a.block(questionWords + strings.Join(questions, "\n"))
	case reply.Waiting:
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true})
	case reply.Stopped && a.dispatcher.host.Context().Err() != nil:
		a.settle(board.Ending{Outcome: board.OutcomeInterrupted, Error: reply.Failure})
	case reply.Stopped:
		a.settle(board.Ending{Outcome: board.OutcomeReclaimed, Error: stoppedInSessionWords(reply.Failure),
			Detail: map[string]any{"manual": true}})
	case reply.Failure != "" && throttled(reply.Cause):
		a.settle(board.Ending{Outcome: board.OutcomeRateLimited, Error: limitedWords(reply.Failure)})
	case reply.Failure != "" && rejected(reply.Cause):
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: refusedWords(a.task.Assignee, reply.Failure, a.task.ID), Counts: true,
			Trip: true, Detail: map[string]any{"terminal_provider": true}})
	case reply.Failure != "" && futile(reply.Cause):
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true})
	case reply.Failure != "":
		return a.retry(reply)
	case reply.Exhausted:
		a.settle(board.Ending{Outcome: board.OutcomeTimedOut, Error: exhaustedWords, Counts: true,
			Detail: map[string]any{"budget_exhausted": true}})
	case a.task.Goal:
		return a.judge(reply)
	default:
		a.violation(violationWords)
	}
	return message{}, false
}

// Whether the provider failed on a limit of its requests or of what may be spent, which passes with time
func throttled(cause string) bool {
	return cause == string(provider.ErrRateLimit) || cause == string(provider.ErrQuota)
}

// Whether the provider refused the credential or the model of the profile, which only a person mends
func rejected(cause string) bool {
	return cause == string(provider.ErrAuth) || cause == string(provider.ErrModelNotFound)
}

// Whether the provider refused the request itself, which the same session sent again only meets again: too long for the model, malformed,
// or held back by its filter
func futile(cause string) bool {
	return cause == string(provider.ErrContextOverflow) || cause == string(provider.ErrInvalidRequest) ||
		cause == string(provider.ErrContentFilter)
}

// Notes in the task's log how its run closed without the dispatcher: the worker's own handoff, or someone else's change; nothing for a
// run no longer on the board, whose task went with its log
func (a *attempt) over(run board.Run) {
	switch {
	case run.ID == 0:
	case slices.Contains(board.Handed, run.Outcome):
		a.log("The worker handed the task back: " + run.Outcome + ".")
	case run.Outcome != "":
		a.log("The run was closed on the board as " + run.Outcome + ".")
	default:
		a.log("The run is no longer the open run of the task.")
	}
}

// Blocks the task for a person with the reason, closing the attempt's run as the worker's own block would; a block the board could not
// write settles the attempt crashed with the reason instead
func (a *attempt) block(reason string) {
	landed, err := a.store.Block(a.quiet, a.task.ID, board.Blocking{Run: a.run.ID, Reason: reason, Kind: board.NeedsInput,
		Actor: dispatcher})
	if err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); refused {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
				Msg("A task was not blocked for a person, as its run closed meanwhile")
			return
		}
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("A task could not be blocked for a person")
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reason, Counts: true})
		return
	}
	a.log(fmt.Sprintf("Blocked for a person, the task now %s: %s", landed.Status, reason))
	log.Info().Str("board", a.slug).Str("task", a.task.ID).Str("status", landed.Status).Msg("Blocked a task of the board for a person")
}

// Most retries in place the setting may give
const maxRecovery = 10

// Waits before each retry in place, the last repeating
var recoveryWaits = []time.Duration{15 * time.Second, 45 * time.Second, 90 * time.Second}

// Goes on in the same session after the model failed, once the wait of the retry passed and the run is still the task's open run; settles
// the attempt crashed once it went on as often as the profile lets it. A failure before any session was made starts the first turn again
func (a *attempt) retry(reply runner.Reply) (message, bool) {
	if _, stopped := a.halted(); stopped {
		return message{}, true
	}
	most := min(max(a.config.GetInt(kanbanconfig.Recovery), 0), maxRecovery)
	if a.retries >= most {
		a.settle(board.Ending{Outcome: board.OutcomeCrashed, Error: reply.Failure, Counts: true})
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
// handoff would; a run closed while the judge was asked ends it as it is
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
// task's own failure limit, else three
func (a *attempt) violation(words string) {
	streak, err := a.store.Violations(a.quiet, a.task.ID)
	if err != nil {
		log.Warn().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("The runs of a task that ended with no handoff could not be counted")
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
