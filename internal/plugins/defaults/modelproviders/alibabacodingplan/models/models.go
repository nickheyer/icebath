package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	alibabacodingplanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: alibabacodingplanconfig.IntlName})
	registry.Register(models.Listed{Provider: alibabacodingplanconfig.CNName})
}
