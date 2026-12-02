package setup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

type steps struct {
	speech *speech.Speech
}

// Registers the step of voice: the service that reads replies aloud, its key or sign-in, or a voice installed on this computer
func Register(host *setup.Setup, sp *speech.Speech) {
	host.Register(steps{speech: sp})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "voice", Title: "Voice", Order: 50, Area: speechconfig.Voice,
		About: "The voice that reads replies aloud and what hears you speak, a service with its key or one installed on this computer."},
		Look: s.look}}
}

// Whether the voice of the profile can speak now, installing nothing: a voice that can't lacks something while voice mode or the replies
// read aloud are on
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	speaking := s.speech.Reading(cfg).Speaking()
	if speaking.Hindrance == nil {
		return firstrun.Found{Done: true, Said: "Replies can be read aloud with " + speaking.Voice.Title + "."}
	}
	on := cfg.GetBool(speechconfig.SpeakReplies) || cfg.GetBool(speechconfig.Input)
	return firstrun.Found{Lacks: on, Said: speaking.Hindrance.Sentence()}
}
