package server

import (
	"cmp"
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
)

// Pickers lists the installed pets for the setting that picks the one shown.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: petconfig.PickPet, Search: true, Choices: s.pickPets}}
}

// pickPets lists each installed pet by name.
func (s *service) pickPets(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	listed, err := s.List(ctx, &petv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return result, err
	}
	for _, pet := range listed.GetPets() {
		result.Options = append(result.Options, config.PickerOption{Value: pet.GetName(), Title: cmp.Or(pet.GetTitle(), pet.GetName()),
			About: pet.GetDescription()})
	}
	return result, nil
}
