// Package lmstudio integrates local LM Studio servers and automatic model preloading.
package lmstudio

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/provider"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/status"
)

func Register(registries *plugins.Registries) {
	l := loader.New(registries.Provider)
	provider.Register(registries.Provider, l)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
	registerRunner(registries.Runner, l)
	doctor.Register(registries.Doctor, registries.Provider, registries.Credentials)
	status.Register(registries.Status, registries.Provider, registries.Credentials, l)
	registerMonitoring(registries.Monitoring, l)
}
