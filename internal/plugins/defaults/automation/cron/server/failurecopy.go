package server

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kinds of failed runs whose notice says more than the error: a pre-run script past its time limit, and a run the pre-run check refused
// to start.
const (
	failScript  = "script_timeout"
	failBlocked = "blocked"
)

// causes says what happened for each provider failure reason, with the job as the subject.
var causes = sync.OnceValue(func() map[provider.Reason]string {
	return map[provider.Reason]string{
		provider.ReasonAuth:              "the provider rejected the job's credentials",
		provider.ReasonAuthPermanent:     "the provider kept rejecting the job's credentials after a refresh",
		provider.ReasonBilling:           "the provider account is out of credit or over its quota",
		provider.ReasonRateLimit:         "the provider rate-limited the job",
		provider.ReasonUpstreamRateLimit: "the model behind the provider was rate-limited",
		provider.ReasonUpstreamBlocked:   "a firewall in front of the provider blocked the request",
		provider.ReasonRegionBlocked:     "the provider does not serve this region",
		provider.ReasonOverloaded:        "the provider was overloaded",
		provider.ReasonServerError:       "the provider had an internal error",
		provider.ReasonTimeout:           "the connection to the provider failed or timed out",
		provider.ReasonContextOverflow:   "the job's prompt and context did not fit the model's context window",
		provider.ReasonPayloadTooLarge:   "the request was larger than the provider accepts",
		provider.ReasonModelNotFound:     "the provider does not have the job's model",
		provider.ReasonPolicyBlocked:     "the provider's account policy blocked the request",
		provider.ReasonContentPolicy:     "the provider's safety filter rejected the job's prompt",
		provider.ReasonGuardrail:         "the provider's prompt-injection guardrail blocked the request",
		provider.ReasonReasoningConfig:   "the provider rejected the requested reasoning effort",
		provider.ReasonEntitlement:       "the account is not entitled to use the job's model",
		provider.ReasonCertificate:       "the provider's TLS certificate could not be verified",
	}
})

// transient lists the reasons a later run may well not hit: the job simply runs again at its next time.
var transient = sync.OnceValue(func() map[provider.Reason]bool {
	return map[provider.Reason]bool{provider.ReasonTimeout: true, provider.ReasonRateLimit: true,
		provider.ReasonUpstreamRateLimit: true, provider.ReasonOverloaded: true, provider.ReasonServerError: true}
})

// action says what to do for a provider failure reason; %[1]s is the job ID.
func action(reason provider.Reason) string {
	switch reason {
	case provider.ReasonBilling:
		return "Top up the account or wait for the limit to reset, or pin another provider with /cron edit %[1]s provider=<name>."
	case provider.ReasonAuth, provider.ReasonAuthPermanent:
		return "Sign in to the provider again in /providers, or with /login from a chat app, or pin a working provider with /cron edit " +
			"%[1]s provider=<name>, then run /cron run %[1]s to retry."
	case provider.ReasonModelNotFound, provider.ReasonEntitlement:
		return "Pick another model with /cron edit %[1]s model=<name>."
	case provider.ReasonUpstreamBlocked:
		return "This is not a problem with the key: set request headers the firewall accepts on the provider in /settings, or pin " +
			"another provider with /cron edit %[1]s provider=<name>."
	case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge:
		return "Shorten the job's prompt with /cron edit %[1]s prompt=<text>, or cut the context it reads."
	case provider.ReasonContentPolicy:
		return "Reword the job's prompt with /cron edit %[1]s prompt=<text>, or pick another model with /cron edit %[1]s model=<name>."
	case provider.ReasonPolicyBlocked:
		return "Retrying will not help: check the account's status and data settings with the provider, or pin another model with " +
			"/cron edit %[1]s model=<name>."
	case provider.ReasonRegionBlocked:
		return "Retrying will not help from here: pin a provider or model that serves this region with /cron edit %[1]s " +
			"provider=<name> model=<name>."
	case provider.ReasonReasoningConfig:
		return "Retrying will not help: set a reasoning effort this model allows with /cron edit %[1]s effort=<level>, or pin " +
			"another model with /cron edit %[1]s model=<name>."
	case provider.ReasonGuardrail:
		return "This is not a problem with the key, and tool output is scanned too: relax the guardrail in the provider account's " +
			"settings, or pin another provider with /cron edit %[1]s provider=<name>."
	case provider.ReasonCertificate:
		return "Check the system clock and the certificates of any proxy in between, then run /cron run %[1]s to retry."
	}
	return "Run it again with /cron run %[1]s, or edit it with /cron edit %[1]s."
}

// failureNotice is the text delivered for a failed run: what happened and what to do, naming the commands that fix or inspect it.
func (s *Scheduler) failureNotice(cfg *config.Config, job *Job, result outcome, ran *runner.Run) string {
	name, id := job.Title(), job.ID
	output := storeOf(cfg).outputs(id)
	switch {
	case result.kind == failBlocked:
		reason := strings.TrimSpace(result.failure)
		if reason != "" && !strings.ContainsAny(reason[len(reason)-1:], ".!?") {
			reason += "."
		}
		return fmt.Sprintf("Job %q did not run: %s Nothing was sent to a model. It is tried again at its next scheduled time; repeats "+
			"of this alert are held back. Check it with /cron doctor.", name, reason)
	case result.kind == failScript:
		return fmt.Sprintf("Job %q failed: its script ran past its time limit, so no model was used. Check the script's output under %s "+
			"or with /cron outputs %s, then run it again with /cron run %s.", name, output, id, id)
	case ran != nil && ran.Reply.Halt == runner.HaltIdle:
		return fmt.Sprintf("Job %q failed: it stalled, doing nothing for too long, and was stopped. See what it was doing in the saved "+
			"output under %s or with /cron outputs %s, then run it again with /cron run %s.", name, output, id, id)
	}
	// An agentless job never reaches a model, so its script's own words, such as a status code it printed, are not a provider failure.
	if ran != nil && !job.NoAgent {
		reason := provider.Reason(ran.Reply.Reason)
		if cause, ok := causes()[reason]; ok {
			act := fmt.Sprintf(action(reason), id)
			pinned := pausing.Pinned(job.Provider, job.Model)
			switch {
			case transient()[reason]:
				// A pinned job's failure notice explains its pin after this text (pinnedNote), so only an unpinned job's fallbacks are told here.
				act = "It runs again at its next scheduled time; /cron run " + id + " tries now."
				if !pinned {
					act = s.fallbacksSaid(cfg) + " " + act
				}
			case reason == provider.ReasonAuthPermanent && strings.TrimSpace(result.failure) != "":
				// The provider's own message says how to reconnect, such as a sign-in method it no longer renews, so signing in the same way
				// again would not help.
				act = strs.Sentence(strs.Full(result.failure)) + " If this job pins its provider, pin another with /cron edit " + id +
					" provider=<name>, then run /cron run " + id + " to retry."
				if !pinned {
					act += " Unpinned jobs use the default model for jobs, set under Jobs in /settings, or else the main model."
				}
			}
			return fmt.Sprintf("Job %q failed: %s. %s Run history: /cron runs %s.", name, cause, act, id)
		}
	}
	return fmt.Sprintf("Job %q failed: %s. Read the full run with /cron outputs %s (output saved under %s). Run it again with /cron run "+
		"%s, edit it with /cron edit %s, or pause it with /cron pause %s.", name, oneLine(result.failure), id, output, id, id, id)
}

// fallbacksSaid tells what became of the fallback models of a failed unpinned run: they failed too, or there are none to take over.
func (s *Scheduler) fallbacksSaid(cfg *config.Config) string {
	if s.host.Fallbacks(cfg) > 0 {
		return "No fallback model succeeded either."
	}
	return "No fallback model is set up: add one under Agent in /settings, or set a default model for jobs under Jobs in /settings."
}

// noticeChars bounds the failure text quoted in a failure notice. The full failure stays in the run's saved output.
const noticeChars = 180

// oneLine condenses a failure to the single line a failure notice quotes: whitespace collapsed, no closing period, and cut to noticeChars.
func oneLine(failure string) string {
	line := strings.TrimRight(strings.Join(strings.Fields(strs.Head(failure, keptErrorChars)), " "), ".")
	if line == "" {
		return "the run failed without saying why"
	}
	if runes := []rune(line); len(runes) > noticeChars {
		line = strings.TrimSpace(string(runes[:noticeChars-3])) + "..."
	}
	return line
}
