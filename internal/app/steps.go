package app

import (
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// A registrant that also offers steps of the first run about the computer the window runs on, which the window alone can look at, such as
// the keys the terminal it runs in sends
type Stepper interface {
	// The steps, each with what was found of it on this computer. Called off the UI loop
	Steps(kit *tui.Kit) []firstrun.Step
}

// Steps of the first run every registrant offers of the window's own computer, in the order they registered. Called off the UI loop
func (r *Registry) Steps(kit *tui.Kit) []firstrun.Step {
	var steps []firstrun.Step
	for _, registrant := range r.registrants.All() {
		if stepper, ok := registrant.(Stepper); ok {
			steps = append(steps, stepper.Steps(kit)...)
		}
	}
	return steps
}
