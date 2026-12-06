package alibabacodingplan

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	alibabacodingplanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/config"
)

// Register lists each Coding Plan kind's models from the kind's OpenAI compatible models listing. The host reads every fact an item
// states.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: alibabacodingplanconfig.IntlName})
	registry.Register(models.Listing{Provider: alibabacodingplanconfig.CNName})
}
