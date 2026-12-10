package server

import (
	"cmp"
	"context"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Longest reply, in characters, that reads as a fragment cut short when it ends without a sentence's end mark
	fragmentLimit = 24
	// Marks a reply that is whole ends with, the end of a code span and a closing parenthesis among them
	sentenceEnds = ".!?。！？`)"
)

// Tells the user why a reply ended with no answer, while Explain odd endings says so (upstream _explain_abnormal_exit). A turn that ended on
// an exit with an explanation of its own, such as its step budget running out, has the explanation as its reply: in place of an empty one,
// after a fragment cut short, and after whatever a stream that stopped early left. The user is shown it and a run delivers it, while the
// model reads what it wrote, or contexts.NoOutput for an empty reply. Any other reply with no answer is explained by why the model stopped it:
// the safety filter of the provider held it back, the model ran out of room before it wrote any, left it unfinished however often it was
// asked to go on, or wrote none. A reply that calls tools is no odd ending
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
	// The store's cause names a session that could not be saved, which ends the turn with its failure before any reply is kept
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
			// Text the explanation alone gives the reply passes the transform_llm_output hooks as any reply does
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
		why = name + " ran out of room for its answer before it wrote any. Send /retry, or pick another model with /model."
	case "incomplete":
		why = name + " left the reply unfinished after repeated requests to continue. Send /retry, or pick another model with /model."
	default:
		why = name + " did not answer this time. Send /retry to ask again, or pick another model with /model."
	}
	a.tell(r, why)
}

// Whether a reply is a short fragment the turn ended on rather than an answer: a few characters with no sentence's end mark, on an exit
// other than one that shows what was recovered from before
func fragmentary(text, exit string) bool {
	if exit == agentfailure.ExitPrior || utf8.RuneCountInString(text) > fragmentLimit {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	return !strings.ContainsRune(sentenceEnds, last)
}
