package setup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

type steps struct {
	languages *languages.Languages
}

// Registers the first step of the first run: the language icebath speaks, asked before anything else from the languages it carries
func Register(host *setup.Setup, lh *languages.Languages) {
	host.Register(steps{languages: lh})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "language", Title: "Language", Order: 10, First: true, Setting: languagesconfig.Use,
		About: "The language of every screen, message and answer of icebath, and the one the agent writes to you in."}, Look: s.look}}
}

// Whether the profile chose a language; one that did not is spoken to in this computer's
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	if id := s.languages.Chosen(cfg); id != "" {
		spoken := s.languages.Language(cfg, id)
		return firstrun.Found{Done: true, Said: "icebath speaks " + spoken.EnglishName() + "."}
	}
	spoken := s.languages.For(cfg)
	return firstrun.Found{Said: "icebath speaks " + spoken.EnglishName() + ", as this computer does, until you choose one.",
		Offers: []string{spoken.Endonym()}}
}
