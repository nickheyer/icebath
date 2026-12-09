package app

import (
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// voicePages lists the pages inside Voice that a Settings search finds: Speech to text, Text to speech and Wake word, each service page
// and each user-defined program page under its part, and each wake word listener on the Listener page. A search for a service setting
// opens that service page, which is more specific than the part page above it
func voicePages(kit *tui.Kit, service speechv1connect.SpeechServiceClient, sp *speech.Speech, name string) []tui.Page {
	wake := "Wake word"
	pages := []tui.Page{
		{Title: recognizers.title, About: recognizers.about, Words: "recognition stt", Argument: AtRecognition, Keys: []string{speechconfig.STT + "."}},
		{Title: voices.title, About: voices.about, Words: "speech tts voice", Argument: AtSpeech, Keys: []string{speechconfig.TTS + "."}},
		{Title: wake, About: "Say a phrase to start talking, hands-free", Argument: AtWake, Keys: []string{speechconfig.Wake + "."}},
	}
	// Listing the services checks what is installed on this computer, which takes time, so the search shows the last listing while a new
	// listing runs
	pages = append(pages, tui.Remembered("voice:"+name, func() []tui.Page { return servicePages(kit, service, name) })...)
	for _, e := range sp.Engines(voice.Here(sp, name)) {
		pages = append(pages, tui.Page{Title: e.Title, Trail: []string{wake, "Listener"}, About: e.About, Words: e.Name, Argument: AtWake + ":" + e.Name})
	}
	return pages
}

// servicePages lists the page for each service and each user-defined program under its part, or nil when the services could not be read
func servicePages(kit *tui.Kit, service speechv1connect.SpeechServiceClient, name string) []tui.Page {
	pages := []tui.Page{}
	if services, err := service.Services(kit.Env.Ctx, &speechv1.ServicesRequest{Profile: name}); err == nil {
		for _, part := range []struct {
			k        kind
			at       string
			services []*speechv1.Service
		}{{recognizers, AtRecognition, services.GetRecognizers()}, {voices, AtSpeech, services.GetVoices()}} {
			for _, s := range part.services {
				page := tui.Page{Title: s.GetTitle(), Trail: []string{part.k.title}, About: s.GetAbout(), Words: s.GetName(), Argument: part.at + ":" + s.GetName()}
				switch {
				case s.GetProgram():
					page.Keys = []string{part.k.table + "." + s.GetName() + "."}
				case s.GetSection() != "":
					page.Keys = []string{s.GetSection() + "."}
				}
				pages = append(pages, page)
			}
		}
		return pages
	}
	return nil
}
