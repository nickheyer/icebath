package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	generatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
)

// Pickers lists the image models and the video models of the generation services.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{
		{Kind: generationconfig.ImageModels, Custom: true, Search: true, Choices: s.pickModels(generatev1.Kind_KIND_IMAGE)},
		{Kind: generationconfig.VideoModels, Custom: true, Search: true, Choices: s.pickModels(generatev1.Kind_KIND_VIDEO)},
	}
}

// pickModels returns the picker choices for one kind of media: the models of the service the question names, or of every service
// that makes the kind when it names none.
func (s *service) pickModels(media generatev1.Kind) func(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
	return func(ctx context.Context, cfg *config.Config, asked config.PickerQuery) (config.PickerResult, error) {
		var result config.PickerResult
		var services []generation.Service
		if asked.Param == "" {
			services = s.services.Making(cfg, kind(media))
		} else if service, ok := s.services.Service(cfg, kind(media), asked.Param); ok {
			services = []generation.Service{service}
		} else {
			result.Note = "There is no generation service named " + asked.Param + "."
		}
		for _, service := range services {
			listed, err := s.Models(ctx, &generatev1.ModelsRequest{Profile: cfg.Profile(), Kind: media, Service: service.Name})
			if err != nil {
				return result, err
			}
			group := cmp.Or(service.Title, service.Name)
			held := false
			for _, model := range listed.GetModels() {
				badge := ""
				if model.GetId() == listed.GetDefault() {
					badge, held = "Default", true
				}
				about := strings.Join(filled(model.GetStrengths(), model.GetPrice(), model.GetSpeed()), ", ")
				result.Options = append(result.Options, config.PickerOption{Value: model.GetId(), Title: cmp.Or(model.GetTitle(), model.GetId()),
					About: about, Group: group, Badge: badge})
			}
			if standard := listed.GetDefault(); standard != "" && !held {
				result.Options = append(result.Options, config.PickerOption{Value: standard, Title: standard, Group: group, Badge: "Default"})
			}
		}
		return result, nil
	}
}

// filled keeps the texts that say something.
func filled(texts ...string) []string {
	var out []string
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}
