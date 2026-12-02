package app

import (
	tea "charm.land/bubbletea/v2"

	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	cupackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Opens the page of cua-driver in Programs, where it is installed, checked, updated and pinned like every program icebath downloads
func (p *page) program() tea.Cmd {
	return p.kit.Open(packagesapp.Screen, profile.Join(p.profile, cupackages.CuaDriver))
}
