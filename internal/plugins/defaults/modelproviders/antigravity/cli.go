package antigravity

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	antigravitycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The Google sign-in auth add runs for an Antigravity account, and the one Antigravity keeps on this computer
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{antigravitycredentials.SignIn, antigravitycredentials.Borrowed}
}
