package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: azurefoundryconfig.Name})
}
