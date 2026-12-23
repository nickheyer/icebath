package prompt

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type section struct {
	languages *languages.Languages
}

func Register(host *prompt.Prompt, l *languages.Languages) {
	host.Register(section{languages: l})
}

// Sections adds a system prompt instruction telling the agent to reply in the active non-English language.
func (s section) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Config == nil || !env.Config.GetBool(languagesconfig.Agent) {
		return nil, nil
	}
	spoken, ok := lang.Spoken(ctx)
	if !ok {
		spoken = s.languages.For(env.Config)
	}
	if spoken.ID() == "en" {
		return nil, nil
	}
	text := "The user reads " + spoken.EnglishName() + " (" + spoken.Endonym() + "). Write to them in " + spoken.EnglishName() +
		" unless they write to you in another language or ask for one."
	return []prompt.Section{{Tier: prompt.Turn, Name: "language", Text: text}}, nil
}
