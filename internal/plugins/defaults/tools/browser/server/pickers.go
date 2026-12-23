package server

import (
	"cmp"
	"context"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
)

// Pickers lists where the agent's browser can run, and the browsers and browser profiles of the server's computer.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{
		{Kind: browserconfig.PickPlace, Choices: s.pickPlaces},
		{Kind: browserconfig.PickProgram, Custom: true, Search: true, Local: true, Choices: s.pickPrograms},
		{Kind: browserconfig.PickProfile, Search: true, Local: true, Choices: s.pickProfiles},
	}
}

// pickPlaces lists each local and cloud browser with whether it is ready.
func (s *service) pickPlaces(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	listed, err := s.Services(ctx, &browserv1.ServicesRequest{Profile: cfg.Profile()})
	if err != nil {
		return result, err
	}
	for _, place := range listed.GetServices() {
		result.Options = append(result.Options, config.PickerOption{
			Value:       place.GetName(),
			Title:       cmp.Or(place.GetTitle(), place.GetName()),
			About:       place.GetAbout(),
			Group:       place.GetGroup(),
			Badge:       place.GetState(),
			Unavailable: !place.GetReady(),
		})
	}
	return result, nil
}

// pickPrograms lists the browsers installed on the server's computer. Only a client on that computer may read them, so any other
// client gets the reason in the note and types a path.
func (s *service) pickPrograms(ctx context.Context, _ *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	installed, err := s.Installed(ctx, &browserv1.InstalledRequest{})
	if err != nil {
		result.Note = err.Error()
		return result, nil
	}
	for _, program := range installed.GetPrograms() {
		result.Options = append(result.Options, config.PickerOption{
			Value: program.GetPath(),
			Title: cmp.Or(program.GetTitle(), program.GetPath()),
			About: program.GetPath(),
			Group: "Installed browsers",
		})
	}
	return result, nil
}

// pickProfiles lists the profiles of the person's own browser on the server's computer, after the choice of the most recent one.
func (s *service) pickProfiles(ctx context.Context, _ *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "", Title: "Most recent profile", About: "The profile opened last"}}}
	installed, err := s.Installed(ctx, &browserv1.InstalledRequest{})
	if err != nil {
		result.Note = err.Error()
		return result, nil
	}
	for _, profile := range installed.GetProfiles() {
		badge := ""
		if profile.GetLast() {
			badge = "Recent"
		}
		result.Options = append(result.Options, config.PickerOption{
			Value: profile.GetFolder(),
			Title: cmp.Or(profile.GetName(), profile.GetFolder()),
			About: profile.GetFolder(),
			Group: cmp.Or(installed.GetBrowser(), "Browser profiles"),
			Badge: badge,
		})
	}
	return result, nil
}
