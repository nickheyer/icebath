package agent

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

type commentary struct{}

func registerSessions(registry *sessions.Registry) {
	registry.Register(commentary{})
}

// Keeps no sessions of its own
func (commentary) Stores() map[string]sessions.Store { return nil }

// Whether the transcripts of the profile show the notes a model writes between steps apart from its reasoning
func (commentary) ShowsCommentary(cfg *config.Config) bool {
	return cfg.GetBool(agentconfig.ShowCommentary) && cfg.GetBool(agentconfig.Interim)
}
