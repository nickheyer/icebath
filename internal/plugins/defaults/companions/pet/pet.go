package pet

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

func Register(registries *plugins.Registries) {
	services, mo := registries.Generation.Host(), registries.Monitoring.Host()
	pets := store.New(registries.Config)
	hatches := hatchery.New(pets, services, mo, registries.Changes, registries.Sessions)
	config.Register(registries.Config, services)
	server.Register(registries.Server, registries.Config, pets, hatches, mo, registries.Changes)
	slash.Register(registries.Slash, pets, hatches, registries.Changes)
	doctor.Register(registries.Doctor, pets, hatches)
	status.Register(registries.Status, pets, hatches)
	registerSecurity(registries.Security)
	registerBackup(registries.Backup)
	monitoring.Register(registries.Monitoring, pets)
}
