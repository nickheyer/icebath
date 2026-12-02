package server

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Tells the person why a reply ended with no answer, while Explain odd endings says so: the safety filter of the provider held it back, the
// model ran out of room before it wrote any, left it unfinished however often it was asked to go on, or wrote none. A reply that answers,
// or calls tools, is no odd ending
func (a *Agent) explain(ctx context.Context, r *run, settings *config.Config, message *sessionsv1.Message) {
	if strings.TrimSpace(message.GetText()) != "" || len(message.GetToolCalls()) > 0 || !settings.GetBool(agentconfig.ExplainEndings) {
		return
	}
	model := "The model"
	if th := turningOf(ctx); th != nil && th.model != "" {
		model = th.model
	}
	var why string
	switch message.GetFinishReason() {
	case "content_filter":
		why = model + " wrote no answer, as the safety filter of the provider held it back. Say it another way, or pick another model with /model."
	case "length", "max_tokens":
		why = model + " ran out of room for its answer before it wrote any. Send /retry, or pick another model with /model."
	case "incomplete":
		why = model + " left the reply unfinished however often it was asked to go on. Send /retry, or pick another model with /model."
	default:
		why = model + " wrote no answer this time. Send /retry to ask again, or pick another model with /model."
	}
	a.tell(r, why)
}
