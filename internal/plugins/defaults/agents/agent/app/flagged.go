package app

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/prompt"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Where the person reads a tool result the scanner flagged
const flaggedSee = "Open the call's result in the session to read it."

// The notice of each finding of the scanner kept on a tool result, under the result in the color of a warning, as alpha shows a flagged
// output: kept with the message, so a session read again shows it as it did live
func (d *drawer) flagged(message *sessionsv1.Message) {
	for _, injection := range message.GetInjections() {
		notice := prompt.Found{From: injection.GetFrom(), Threats: injection.GetThreats(), Did: injection.GetDid(), See: flaggedSee}.Notice()
		for _, line := range strings.Split(ansi.Wordwrap(notice, max(d.w-2, 1), " "), "\n") {
			d.add(render.Warm(line, d.look))
		}
	}
}
