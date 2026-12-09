package app

import (
	"github.com/nickheyer/icebath/v2/internal/prompt"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Where the user reads a tool result the scanner flagged
const flaggedSee = "Open the call's result in the session to read it."

// flagged adds a notice for each scanner finding saved with a tool result, under the result, each a block apart, in the warning color. The
// findings are saved with the message, so a session read again shows them the same way it did live. A finding names where the text came
// from, such as a page's address, so the notice is drawn through safeLine.
func (d *drawer) flagged(message *sessionsv1.Message) {
	for _, injection := range message.GetInjections() {
		notice := prompt.Found{From: injection.GetFrom(), Threats: injection.GetThreats(), Did: injection.GetDid(), See: flaggedSee}.Notice()
		d.gap()
		d.text("", safeLine(notice), func(part string) string { return render.Warm(part, d.look) })
	}
}
