package docker

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/profile"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	terminal.Register(registries.Terminal, registries.Skills)
	profile.Register(registries.Profile)
	doctor.Register(registries.Doctor)
	security.Register(registries.Security)
	uninstall.Register(registries.Uninstall, registries.Terminal.Host())
}
