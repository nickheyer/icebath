package sessionsearch

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/sessionsearch/tools"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Instructs the agent to search past sessions before asking the user to repeat context
const guidance = "When the user references something from a past conversation or you suspect relevant cross-session context exists, use " +
	"session_search to recall it before asking them to repeat themselves."

type sections struct{}

func registerPrompt(registry *prompt.Registry) {
	registry.Register(sections{})
}

func (sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if !env.Offers(tools.Name) {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Stable, Name: "session search guidance", Text: guidance}}, nil
}
