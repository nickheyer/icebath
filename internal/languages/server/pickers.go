package server

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
)

// Pickers lists the languages of a profile for the setting that picks the one icebath speaks.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: languagesconfig.PickLanguage, Search: true, Choices: s.pickLanguages}}
}

// pickLanguages lists each language under the name its speakers use, with the English name beside it.
func (s *service) pickLanguages(_ context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	for _, id := range s.languages.Ids(cfg) {
		known := s.languages.Language(cfg, id).Known()
		badge := ""
		if known.RTL {
			badge = "Right to left"
		}
		result.Options = append(result.Options, config.PickerOption{Value: id, Title: cmp.Or(known.Endonym, id), About: known.English, Badge: badge})
	}
	return result, nil
}
