package migrate

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Register declares environment keys used by speech voices, recognizers, live voice services, and wake word engines for migration.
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
		for _, talker := range registry.Talkers(cfg) {
			if slices.Contains(talker.Setup.Keys, name) {
				return "live voice " + strs.Filled(talker.Title, talker.Name)
			}
		}
		for _, engine := range registry.Engines(cfg) {
			if engine.KeyEnv != "" && engine.KeyEnv == name {
				return "wake word " + strs.Filled(engine.Title, engine.Name)
			}
		}
		return ""
	}))
}
