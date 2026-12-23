package terminals

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/vercel"
)

func Register(registries *plugins.Registries) {
	local.Register(registries)
	docker.Register(registries)
	singularity.Register(registries)
	modal.Register(registries)
	daytona.Register(registries)
	vercel.Register(registries)
	ssh.Register(registries)
	device.Register(registries)
}
