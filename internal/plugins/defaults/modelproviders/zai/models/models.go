package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	zaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: zaiconfig.Name})
}
