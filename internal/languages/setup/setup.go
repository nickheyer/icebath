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

// Register adds the initial language selection step to first-run setup.
func Register(host *setup.Setup, lh *languages.Languages) {
	host.Register(steps{languages: lh})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "language", Title: "Language", Order: 10, First: true, Setting: languagesconfig.Use,
		About: "The language for icebath's screens and messages, and for the agent's replies."}, Look: s.look}}
}

// look reports the active language for first-run setup.
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	if id := s.languages.Chosen(cfg); id != "" {
		spoken := s.languages.Language(cfg, id)
		return firstrun.Found{Done: true, Said: "icebath is set to " + spoken.EnglishName() + "."}
	}
	spoken := s.languages.For(cfg)
	return firstrun.Found{Said: "icebath is using " + spoken.EnglishName() + " from system settings until you choose a language.",
		Offers: []string{spoken.Endonym()}}
}
