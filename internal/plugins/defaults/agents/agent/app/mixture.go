package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// moa opens the Mixtures settings page when invoked without arguments.
func (c *chat) moa(argument string) (tea.Cmd, bool) {
	if argument != "" {
		return nil, false
	}
	return c.kit.Open(configapp.Settings, profile.Join(c.menuProfile(), agentconfig.Mixtures)), true
}
