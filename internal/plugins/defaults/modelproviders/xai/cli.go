package xai

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	xaicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the xAI OAuth sign-in flow.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{xaicredentials.SignIn}
}
