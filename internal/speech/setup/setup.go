package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
)

type steps struct {
	speech *speech.Speech
}

// Register adds the first-run setup check for voice.
func Register(host *setup.Setup, sp *speech.Speech) {
	host.Register(steps{speech: sp})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "voice", Title: "Voice", Order: 50, Area: speechconfig.Voice,
		About: "Voice used for spoken replies and speech recognition, configured via an API key or local install."},
		Look: s.look}}
}

// look checks whether the profile's configured voice is ready.
func (s steps) look(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
	speaking := s.speech.Reading(cfg).Speaking()
	if speaking.Hindrance == nil {
		return firstrun.Found{Done: true, Said: "Replies can be read aloud with " + speaking.Voice.Title + "."}
	}
	on := cfg.GetBool(speechconfig.SpeakReplies) || cfg.GetBool(speechconfig.HereEnabled)
	return firstrun.Found{Lacks: on, Said: speaking.Hindrance.Sentence()}
}
