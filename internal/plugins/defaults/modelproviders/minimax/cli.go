package minimax

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	minimaxcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The MiniMax sign-ins auth add runs, the China portal's for --type oauth-cn. The global sign-in also signs in the keyed MiniMax kinds
// asked for an OAuth sign-in, at the China portal for minimax-cn, and keeps the account at a MiniMax OAuth provider
func (signins) SignIns() []credentials.SignIn {
	global := minimaxcredentials.SignIn
	global.For = map[string]map[string]string{minimaxconfig.GlobalName: {}, minimaxconfig.CNName: {"region": "cn"}}
	return []credentials.SignIn{global, minimaxcredentials.SignInCN}
}
