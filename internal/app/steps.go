package app

import (
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Stepper is a registrant that also offers first-run steps about the computer that runs the window. These steps check things that only the
// window can inspect, for example the keys that its terminal sends
type Stepper interface {
	// Steps returns the steps, each with the result that the check found on this computer. It is called off the UI loop
	Steps(kit *tui.Kit) []firstrun.Step
}

// Steps returns the first-run steps that every registrant offers for the computer that runs the window, in registration order. It is
// called off the UI loop
func (r *Registry) Steps(kit *tui.Kit) []firstrun.Step {
	var steps []firstrun.Step
	for _, registrant := range r.registrants.All() {
		if stepper, ok := registrant.(Stepper); ok {
			steps = append(steps, stepper.Steps(kit)...)
		}
	}
	return steps
}
