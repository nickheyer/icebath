package app

import (
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// voicePages returns the searchable Voice subpages for Settings, including services, custom programs, and wake word listeners.
func voicePages(kit *tui.Kit, service speechv1connect.SpeechServiceClient, sp *speech.Speech, name string) []tui.Page {
	wake := "Wake word"
	pages := []tui.Page{
		{Title: recognizers.title, About: recognizers.about, Words: "recognition stt", Argument: AtRecognition, Keys: []string{speechconfig.STT + "."}},
		{Title: voices.title, About: voices.about, Words: "speech tts voice", Argument: AtSpeech, Keys: []string{speechconfig.TTS + "."}},
		{Title: partTitle()[speechconfig.Live], About: "A voice model that talks and passes work to the agent", Words: "live realtime webrtc",
			Argument: AtLive, Keys: []string{speechconfig.Live + "."}},
		{Title: wake, About: "Say a phrase to start talking, hands-free", Argument: AtWake, Keys: []string{speechconfig.Wake + "."}},
	}
	// Cache service discovery because checking local installations can take a moment.
	pages = append(pages, kit.Remembered("voice:"+name, func() []tui.Page { return servicePages(kit, service, name) })...)
	for _, e := range sp.Engines(voice.Here(sp, name)) {
		pages = append(pages, tui.Page{Title: e.Title, Trail: []string{wake, "Listener"}, About: e.About, Words: e.Name, Argument: AtWake + ":" + e.Name})
	}
	return pages
}

// servicePages returns pages for each service, live voice service and custom program, or nil if services could not be read.
func servicePages(kit *tui.Kit, service speechv1connect.SpeechServiceClient, name string) []tui.Page {
	pages := []tui.Page{}
	if services, err := service.Services(kit.Env.Ctx, &speechv1.ServicesRequest{Profile: name}); err == nil {
		for _, part := range []struct {
			k        kind
			at       string
			services []*speechv1.Service
		}{{recognizers, AtRecognition, services.GetRecognizers()}, {voices, AtSpeech, services.GetVoices()},
			{talkers, AtLive, services.GetTalkers()}} {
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
