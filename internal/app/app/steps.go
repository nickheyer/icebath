package app

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// The step of the first run of the terminal the window runs in: whether it gives the app every key it acts on, which /terminal-setup sets
// it up to, shown as a plan before anything is written. A terminal icebath knows nothing of, or one on the computer a person connects from,
// has no step here
func (screens) Steps(kit *tui.Kit) []firstrun.Step {
	step := firstrun.Step{ID: "terminal-keys", Title: "Your terminal's keys", Order: 100, Here: true, Slash: "/terminal-setup",
		About: "Whether the terminal icebath runs in sends every key it acts on, such as shift+enter for a new line, and the changes that " +
			"make it, shown before anything is written."}
	sys := termsetup.Here(kit.Env.Ctx)
	terminals := termsetup.Detect(sys)
	if len(terminals) == 0 || termsetup.Remote(sys) {
		step.Found.Absent = true
		return []firstrun.Step{step}
	}
	// Terminals the setup can give the keys they miss, and what the setup refuses to change, which the person changes themselves as each
	// refusal says
	var missing, names, kept []string
	for _, t := range terminals {
		plan := termsetup.Setup(t, sys)
		switch {
		case plan.Done():
		case plan.Refused != "":
			kept = append(kept, plan.Refused)
		default:
			names = append(names, t.Name)
			missing = append(missing, plan.Missing...)
		}
	}
	if len(names) == 0 && len(kept) == 0 {
		step.Found = firstrun.Found{Done: true, Said: strs.And(terminalNames(terminals)) + " sends the app every key it acts on."}
		return []firstrun.Step{step}
	}
	var said []string
	if len(names) > 0 {
		said = append(said, strs.And(names)+" does not send the app "+strs.And(strs.Unique(missing))+" yet.")
	}
	step.Found = firstrun.Found{Said: strings.Join(append(said, kept...), " "), Offers: names}
	return []firstrun.Step{step}
}

// Names of the terminals, as a person knows them
func terminalNames(terminals []termsetup.Terminal) []string {
	names := make([]string, len(terminals))
	for i, t := range terminals {
		names[i] = t.Name
	}
	return names
}
