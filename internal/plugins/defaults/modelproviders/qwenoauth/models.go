package qwenoauth

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
)

// Register registers the Qwen portal's model listing.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: qwenoauthconfig.Name})
}
