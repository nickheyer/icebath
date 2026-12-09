package relay

import (
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the run of a delivery came out for it
type verdict struct {
	// It goes back to wait for another run, and whether its icebath stopped under it before its reply began
	again, cut bool
	end        mail.End
}

// A delivery refused as not delivered for the word and the sentence given
func refusal(reason, why string) mail.End {
	return mail.End{Status: mail.Refused, Reason: reason, Error: why}
}

// Why a delivery is refused once its queue wait passed before its reply began
func (f *follow) busyWhy() string {
	d := f.delivery
	return fmt.Sprintf("The Bot Session for %s was busy with other replies for %s, so the message was not delivered. It is safe to send it again.",
		strs.Filled(d.Target, d.Bot), strs.Span(d.Wait))
}

// The end of a delivery refused for its queue wait
func (f *follow) busyEnd() mail.End {
	return refusal(mail.Busy, f.busyWhy())
}

// The end of a delivery refused for its lifetime: how long it waited, never given to its bot, against the longest a message may wait
func (f *follow) expiredEnd() mail.End {
	d := f.delivery
	lifetime := f.relay.lifetime(home(d))
	return refusal(mail.Expired, fmt.Sprintf("The message for %s waited %s to be taken up, longer than the %s a message may wait, so it was "+
		"not delivered. It is safe to send it again.", strs.Filled(d.Target, d.Bot), waited(time.Since(d.Created), lifetime),
		strs.Span(lifetime)))
}

// Length of time a delivery waited as a user reads it beside its lifetime: in its largest whole unit, each smaller one added while it does not
// yet read longer than the lifetime, such as 2 hours, or 15 minutes and 4 seconds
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

// Kinds of failure of a provider that a try again may mend
var transient = strs.Set(string(provider.ErrRateLimit), string(provider.ErrServer), string(provider.ErrNetwork),
	string(provider.ErrEmptyResponse))

// Word of why a reply failed: the kind of failure of its provider when it failed on one, otherwise unknown
func reason(reply runner.Reply) string {
	if cause := strings.TrimSpace(reply.Cause); cause != "" {
		return cause
	}
	return mail.Unknown
}

// What the run of the delivery came to, began saying whether its reply began: refused for its queue wait, or for icebath stopping under
// it time after time before it began. Cancelled for a stop asked of it, or of its run. Back to wait when icebath stopped, the profile's
// folder moved or its session was deleted before its reply began, not known when its reply began. Failed past the limit of its time, or
// with what its reply failed for, once a failure a try again may mend was tried again. Else settled with the reply, silent when the bot
// said nothing or only that it has nothing to say. A run whose icebath went away before it ended, which the runner's keeper ended as cut,
// is cut as one icebath stopped under is
func (f *follow) judge(reply runner.Reply, began bool) verdict {
	d := f.delivery
	f.mu.Lock()
	busy, asked, why := f.busy, f.asked, f.why
	f.mu.Unlock()
	cut := reply.Halt == runner.HaltCut || reply.Halt == runner.HaltShutdown || reply.Halt == runner.HaltProfile ||
		reply.Halt == runner.HaltSession || reply.Halt == runner.HaltPaused
	switch {
	case busy && !began:
		return verdict{end: f.busyEnd()}
	case asked:
		return verdict{end: mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: why}}
	case cut && !began && d.Cuts+1 < mostCuts:
		return verdict{again: true, cut: true}
	case cut && !began:
		return verdict{end: refusal(mail.CutOff, fmt.Sprintf("icebath stopped before the bot could answer, %d times, so the message was not "+
			"delivered. It is safe to send it again.", mostCuts))}
	case cut:
		return verdict{end: mail.End{Status: mail.Ambiguous, Reason: mail.CutOff, Error: "icebath stopped while the bot answered, so " +
			"whether it finished is not known. The message reached it, so don't send it again."}}
	case reply.Halt == runner.HaltLimit || reply.Halt == runner.HaltIdle:
		return verdict{end: mail.End{Status: mail.Failed, Reason: mail.Deadline, Error: strs.Full(strs.Filled(reply.Failure,
			"The reply exceeded its time limit."))}}
	case reply.Stopped:
		return verdict{end: mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: strs.Full(strs.Filled(reply.Failure,
			"It was stopped before it was answered."))}}
	case strings.TrimSpace(reply.Failure) != "":
		word := reason(reply)
		if transient[word] && d.Tries < mostTries {
			return verdict{again: true}
		}
		return verdict{end: mail.End{Status: mail.Failed, Reason: word, Error: strs.Full(reply.Failure)}}
	}
	return verdict{end: settled(reply.Text)}
}

// A delivery answered with the text, silent when it says nothing or only that the bot has nothing to say
func settled(text string) mail.End {
	text = strings.TrimSpace(text)
	if text == "" || runner.IsSilent(text) {
		return mail.End{Status: mail.Settled, Silent: true}
	}
	return mail.End{Status: mail.Settled, Reply: text}
}
