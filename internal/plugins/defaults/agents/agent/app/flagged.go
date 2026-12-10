package app

import (
	"github.com/nickheyer/icebath/v2/internal/prompt"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Prompt shown when a tool result contains flagged injection findings.
const flaggedSee = "Open the tool call result in the session to inspect it."

// flagged renders sanitized warning notices for injection findings saved on a tool result.
func (d *drawer) flagged(message *sessionsv1.Message) {
	for _, injection := range message.GetInjections() {
		notice := prompt.Found{From: injection.GetFrom(), Threats: injection.GetThreats(), Did: injection.GetDid(), See: flaggedSee}.Notice()
		d.gap()
		d.text("", safeLine(notice), func(part string) string { return render.Warm(part, d.look) })
	}
}
