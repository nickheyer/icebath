package server

import (
	"cmp"
	"context"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// fragmentLimit is the maximum length of a reply treated as an incomplete fragment without terminal punctuation.
	fragmentLimit = 24
	// sentenceEnds lists punctuation characters that terminate a complete reply.
	sentenceEnds = ".!?。！？`)"
)

// explain notifies the user or replaces empty or truncated replies with an explanation when ExplainEndings is enabled (upstream _explain_abnormal_exit).
func (a *Agent) explain(ctx context.Context, r *run, settings *config.Config, message *sessionsv1.Message) {
	if len(message.GetToolCalls()) > 0 || !settings.GetBool(agentconfig.ExplainEndings) {
		return
	}
	th := turningOf(ctx)
	model, exit := "", ""
	if th != nil {
		model, exit = th.model, th.exit
	}
	text := strings.TrimSpace(message.GetText())
	// Store persistence errors abort the turn before a reply is committed.
	if why := agentfailure.Explain(exit, fault.CauseUnknown, model); why != "" && (text == "" || exit == agentfailure.ExitPartial ||
		fragmentary(text, exit)) {
		if message.GetSent() == "" {
			message.Sent = message.GetText()
			if text == "" {
				message.Sent = contexts.NoOutput
			}
		}
		if text != "" {
			message.Text = text + "\n\n" + why
			if th != nil {
				th.final = message.GetText()
			}
			return
		}
		message.Text = why
		if th != nil {
			// Pass fallback explanation text through transform_llm_output hooks.
			th.final = why
			a.transform(ctx, settings, message)
		}
		return
	}
	if text != "" {
		return
	}
	name := cmp.Or(model, "The model")
	var why string
	switch message.GetFinishReason() {
	case "content_filter":
		why = name + " did not answer because the provider's safety filter blocked it. Rephrase your message, or pick another model with /model."
	case "length", "max_tokens":
		why = name + " ran out of output space before writing an answer. Send /retry, or pick another model with /model."
	case "incomplete":
		why = name + " left the reply unfinished after repeated requests to continue. Send /retry, or pick another model with /model."
	default:
		why = name + " did not answer this time. Send /retry to ask again, or pick another model with /model."
	}
	a.tell(r, why)
}

// fragmentary reports whether text is a short fragment lacking terminal punctuation on an abnormal exit.
func fragmentary(text, exit string) bool {
	if exit == agentfailure.ExitPrior || utf8.RuneCountInString(text) > fragmentLimit {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	return !strings.ContainsRune(sentenceEnds, last)
}
