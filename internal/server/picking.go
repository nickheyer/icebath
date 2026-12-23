package server

import "github.com/lotekrelay/icebath/v2/internal/config"

// Picking is a registrant whose feature owns picker kinds and lists their choices for ConfigService.Options.
type Picking interface {
	// Pickers returns one picker for each kind the feature owns.
	Pickers() []config.Picker
}

// Pickers collects the pickers of every Picking registrant in registration order.
func (r *Registry) Pickers() []config.Picker {
	var all []config.Picker
	for _, registrant := range r.registrants {
		if picking, ok := registrant.(Picking); ok {
			all = append(all, picking.Pickers()...)
		}
	}
	return all
}
