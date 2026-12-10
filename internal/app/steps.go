package app

import (
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Stepper is implemented by registrants that provide terminal-side first-run diagnostic steps off the UI loop.
type Stepper interface {
	// Steps returns diagnostic steps for the local terminal environment. Called off the UI loop.
	Steps(kit *tui.Kit) []firstrun.Step
}

// Steps collects first-run diagnostic steps from all Stepper registrants in registration order. Called off the UI loop.
func (r *Registry) Steps(kit *tui.Kit) []firstrun.Step {
	var steps []firstrun.Step
	for _, registrant := range r.registrants.All() {
		if stepper, ok := registrant.(Stepper); ok {
			steps = append(steps, stepper.Steps(kit)...)
		}
	}
	return steps
}
