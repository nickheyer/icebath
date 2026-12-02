package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// /moa alone opens the Mixtures area of the settings; with words it goes to the server
func (c *chat) moa(argument string) (tea.Cmd, bool) {
	if argument != "" {
		return nil, false
	}
	return c.kit.Open(configapp.Settings, profile.Join(c.menuProfile(), agentconfig.Mixtures)), true
}
