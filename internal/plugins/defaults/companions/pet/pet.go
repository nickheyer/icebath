package pet

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

func Register(registries *plugins.Registries) {
	services, mo := registries.Generation.Host(), registries.Monitoring.Host()
	pets := store.New(registries.Config)
	hatches := hatchery.New(pets, services, mo)
	config.Register(registries.Config, services)
	server.Register(registries.Server, registries.Config, pets, hatches, mo)
	app.Register(registries.App, registries.Views)
	doctor.Register(registries.Doctor, pets, hatches)
	status.Register(registries.Status, pets, hatches)
	security.Register(registries.Security)
	backup.Register(registries.Backup)
	monitoring.Register(registries.Monitoring, pets)
}
