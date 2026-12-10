package app

import (
	tea "charm.land/bubbletea/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	cupackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// program opens the cua-driver entry in Programs.
func (p *page) program() tea.Cmd {
	return p.kit.Open(packagesapp.Screen, profile.Join(p.profile, cupackages.CuaDriver))
}
