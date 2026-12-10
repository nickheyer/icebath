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

// SignIns returns the Google sign-in methods for auth add on Antigravity.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{antigravitycredentials.SignIn, antigravitycredentials.Borrowed}
}
