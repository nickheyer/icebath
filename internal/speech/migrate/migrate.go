package migrate

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Says which keys the voices and the recognizers of speech read, so a key another agent kept for its voice comes into the profile's .env
// under the variable a voice here reads
func Register(host *migrate.Migrate, registry *speech.Registry) {
	host.Register(migrate.Reads(func(cfg *config.Config, name string) string {
		for _, voice := range registry.Voices(cfg) {
			if slices.Contains(voice.Setup.Keys, name) {
				return "the voice " + strs.Filled(voice.Title, voice.Name)
			}
		}
		for _, recognizer := range registry.Recognizers(cfg) {
			if slices.Contains(recognizer.Setup.Keys, name) {
				return "the transcription " + strs.Filled(recognizer.Title, recognizer.Name)
			}
		}
		return ""
	}))
}
