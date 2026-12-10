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

// Stores returns nil because the agent uses the shared session store.
func (commentary) Stores() map[string]sessions.Store { return nil }

// ShowsCommentary reports whether profile transcripts display intermediate model commentary separately from reasoning.
func (commentary) ShowsCommentary(cfg *config.Config) bool {
	return cfg.GetBool(agentconfig.ShowCommentary) && cfg.GetBool(agentconfig.Interim)
}
