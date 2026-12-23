package server

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
)

// Pickers lists the places a run can deliver to for settings that pick one.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: runnerconfig.PickDeliver, Custom: true, Search: true, Choices: s.pickDeliveries}}
}

// pickDeliveries lists every delivery address the runner offers. A target that needs the rest of its address ends in a colon for the
// person to complete, and an address that cannot be delivered to at the moment says why.
func (s *service) pickDeliveries(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	for _, choice := range s.runner.Destinations(ctx, cfg) {
		badge := ""
		if choice.Home {
			badge = "Home"
		}
		result.Options = append(result.Options, config.PickerOption{
			Value:       choice.Address,
			Title:       choice.Title,
			About:       cmp.Or(choice.Unready, choice.About),
			Group:       choice.Group,
			Badge:       badge,
			Unavailable: choice.Unready != "",
		})
	}
	return result, nil
}
