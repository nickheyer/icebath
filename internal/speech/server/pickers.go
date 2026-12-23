package server

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Pickers lists the microphones and the speakers of the server's computer for settings that pick one.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{
		{Kind: speechconfig.Microphone, Custom: true, Search: true, Local: true, Choices: s.pickMicrophones},
		{Kind: speechconfig.Speaker, Custom: true, Search: true, Local: true, Choices: s.pickSpeakers},
	}
}

// pickMicrophones lists the default microphone first, then each audio input the server's computer has.
func (s *service) pickMicrophones(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "", Title: "Default microphone", About: "Whichever input the system uses"}}}
	request := &speechv1.MicrophonesRequest{}
	if cfg != nil {
		request.Profile = cfg.Profile()
	}
	found, err := s.Microphones(ctx, request)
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

// pickSpeakers lists the default speaker first, then each audio output the server's computer has.
func (s *service) pickSpeakers(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "", Title: "Default speaker", About: "Whichever output the system uses"}}}
	request := &speechv1.SpeakersRequest{}
	if cfg != nil {
		request.Profile = cfg.Profile()
	}
	found, err := s.Speakers(ctx, request)
	if err != nil {
		return result, err
	}
	result.Note = found.GetError()
	for _, speaker := range found.GetSpeakers() {
		badge := ""
		if speaker.GetDefault() {
			badge = "Default"
		}
		result.Options = append(result.Options, config.PickerOption{
			Value: speaker.GetValue(),
			Title: cmp.Or(speaker.GetName(), speaker.GetValue()),
			About: speaker.GetHost(),
			Group: "Speakers",
			Badge: badge,
		})
	}
	return result, nil
}
