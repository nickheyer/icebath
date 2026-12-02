package alibabacodingplan

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
