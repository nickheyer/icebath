package server

import (
	"cmp"
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Pickers lists the microphones of the server's computer for settings that pick one.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: speechconfig.Microphone, Custom: true, Search: true, Local: true, Choices: s.pickMicrophones}}
}

// pickMicrophones lists the default microphone first, then each audio input the server's computer has.
func (s *service) pickMicrophones(ctx context.Context, _ *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "", Title: "Default microphone", About: "Whichever input the system uses"}}}
	found, err := s.Microphones(ctx, &speechv1.MicrophonesRequest{})
	if err != nil {
		return result, err
	}
	result.Note = found.GetError()
	for _, microphone := range found.GetMicrophones() {
		badge := ""
		if microphone.GetDefault() {
			badge = "Default"
		}
		result.Options = append(result.Options, config.PickerOption{
			Value: microphone.GetValue(),
			Title: cmp.Or(microphone.GetName(), microphone.GetValue()),
			About: microphone.GetHost(),
			Group: "Microphones",
			Badge: badge,
		})
	}
	return result, nil
}
