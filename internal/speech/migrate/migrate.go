package migrate

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Register declares environment keys used by speech voices and recognizers for migration.
func Register(host *migrate.Migrate, registry *speech.Registry) {
	host.Register(migrate.Reads(func(cfg *config.Config, name string) string {
		for _, voice := range registry.Voices(cfg) {
			if slices.Contains(voice.Setup.Keys, name) {
				return "voice " + strs.Filled(voice.Title, voice.Name)
			}
		}
		for _, recognizer := range registry.Recognizers(cfg) {
			if slices.Contains(recognizer.Setup.Keys, name) {
				return "transcription " + strs.Filled(recognizer.Title, recognizer.Name)
			}
		}
		return ""
	}))
}
