package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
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
		About: "The language for icebath's messages and the text clients show, and for the agent's replies."}, Look: s.look}}
}

// look reports the active language for first-run setup. With no language chosen, a caller on the server's computer is told the
// language the system settings give, and any other caller is told the language the server answers it in.
func (s steps) look(ctx context.Context, cfg *config.Config, caller setup.Caller) firstrun.Found {
	if id := s.languages.Chosen(cfg); id != "" {
		spoken := s.languages.Language(cfg, id)
		return firstrun.Found{Done: true, Said: "icebath is set to " + spoken.EnglishName() + "."}
	}
	if answered, ok := lang.Spoken(ctx); ok && !caller.Here {
		return firstrun.Found{
			Said:   "No language is set for this profile yet, so icebath uses " + answered.EnglishName() + ".",
			Offers: []string{answered.Endonym()},
		}
	}
	spoken := s.languages.For(cfg)
	return firstrun.Found{
		Said:   "icebath is using " + spoken.EnglishName() + " from system settings until you choose a language.",
		Offers: []string{spoken.Endonym()},
	}
}
