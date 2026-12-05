package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	upstageconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: upstageconfig.Name})
}
