package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	nvidiaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: nvidiaconfig.Name})
}
