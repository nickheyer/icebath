package widgets

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/service"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/status"
)

func Register(registries *plugins.Registries) {
	fetcher := service.New()
	config.Register(registries.Config)
	extensions.Register(registries.Extensions, fetcher)
	doctor.Register(registries.Doctor, fetcher)
	status.Register(registries.Status, fetcher)
}
