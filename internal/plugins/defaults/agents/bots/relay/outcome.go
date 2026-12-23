package relay

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Outcome of evaluating a delivery run
type verdict struct {
	// Whether to requeue the delivery, and whether the process stopped before the reply started
	again, cut bool
	end        mail.End
}

// Builds a refused mail.End with the given reason code and error message.
func refusal(reason, why string) mail.End {
	return mail.End{Status: mail.Refused, Reason: reason, Error: why}
}

// Formats the refusal message when a delivery exceeds its queue wait budget.
func (f *follow) busyWhy() string {
	d := f.delivery
	return fmt.Sprintf("The Bot Session for %s was busy with other replies for %s, so the message was not delivered. It is safe to send it again.",
		strs.Filled(d.Target, d.Bot), strs.Span(d.Wait))
}

// Returns the mail.End for a delivery that exceeded its queue wait budget.
func (f *follow) busyEnd() mail.End {
	return refusal(mail.Busy, f.busyWhy())
}

// Returns the mail.End for a delivery that expired before dispatch.
func (f *follow) expiredEnd() mail.End {
	d := f.delivery
	lifetime := f.relay.lifetime(home(d))
	return refusal(mail.Expired, fmt.Sprintf("The message for %s waited %s to be processed, exceeding the %s maximum wait, so it was "+
		"not delivered. It is safe to send it again.", strs.Filled(d.Target, d.Bot), waited(time.Since(d.Created), lifetime),
		strs.Span(lifetime)))
}

// Formats the elapsed wait duration using the largest units needed to show it exceeds lifetime (e.g., "2 hours" or "15 minutes and 4 seconds").
func waited(age, lifetime time.Duration) string {
	var parts []string
	var shown time.Duration
	for _, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second, time.Millisecond} {
		if shown > lifetime {
			break
		}
		if whole := (age - shown).Truncate(unit); whole > 0 {
			parts = append(parts, strs.Span(whole))
			shown += whole
		}
	}
	if shown <= lifetime {
		return strs.Span(age)
	}
	return strs.And(parts)
}

// Provider failure causes eligible for one automatic retry. A context overflow is retried too, because the retry starts from the
// compacted session, unless the failed message is still the open tail of the session (reconsider).
var transient = []string{string(provider.ErrRateLimit), string(provider.ErrServer), string(provider.ErrNetwork),
	string(provider.ErrEmptyResponse), string(provider.ErrContextOverflow)}

// Returns the failure cause from reply, defaulting to mail.Unknown.
func reason(reply runner.Reply) string {
	if cause := strings.TrimSpace(reply.Cause); cause != "" {
		return cause
	}
	return mail.Unknown
}

// Maps a runner reply and whether generation began to a delivery verdict (requeue, refuse, cancel, fail, ambiguous, or settled).
func (f *follow) judge(reply runner.Reply, began bool) verdict {
	d := f.delivery
	f.mu.Lock()
	busy, asked, held, why := f.busy, f.asked, f.held, f.why
	f.mu.Unlock()
	paused := reply.Halt == runner.HaltPaused || (reply.Halt == runner.HaltAsked && held && !asked)
	cut := reply.Halt == runner.HaltCut || reply.Halt == runner.HaltShutdown || reply.Halt == runner.HaltProfile ||
		reply.Halt == runner.HaltSession || paused
	switch {
	case busy && !began:
		return verdict{end: f.busyEnd()}
	case asked:
		return verdict{end: mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: why}}
	case paused && !began:
		return verdict{again: true, cut: false}
	case cut && !began && d.Cuts+1 < mostCuts:
		return verdict{again: true, cut: true}
	case cut && !began:
		return verdict{end: refusal(mail.CutOff, fmt.Sprintf("icebath stopped %d times before the bot could answer, so the message was not "+
			"delivered. It is safe to send it again.", mostCuts))}
	case cut:
		return verdict{end: mail.End{Status: mail.Ambiguous, Reason: mail.CutOff, Error: "icebath stopped while the bot was answering, so " +
			"whether it finished is unknown. The message reached the bot, so do not send it again."}}
	case reply.Halt == runner.HaltLimit || reply.Halt == runner.HaltIdle:
		return verdict{end: mail.End{Status: mail.Failed, Reason: mail.Deadline, Error: strs.Full(strs.Filled(reply.Failure,
			"The reply exceeded its time limit."))}}
	case reply.Stopped:
		return verdict{end: mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: strs.Full(strs.Filled(reply.Failure,
			"The message was stopped before it was answered."))}}
	case strings.TrimSpace(reply.Failure) != "":
		word := reason(reply)
		if slices.Contains(transient, word) && d.Tries < mostTries {
			return verdict{again: true}
		}
		return verdict{end: mail.End{Status: mail.Failed, Reason: word, Error: strs.Full(reply.Failure)}}
	}
	return verdict{end: settled(reply.Text)}
}

// Returns a settled mail.End from text, marking it silent if empty or equal to the silent token and stripping a trailing silent token.
func settled(text string) mail.End {
	text = strings.TrimSpace(unsilenced(text))
	if text == "" || runner.IsSilent(text) {
		return mail.End{Status: mail.Settled, Silent: true}
	}
	return mail.End{Status: mail.Settled, Reply: text}
}
