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

// SignIns returns the MiniMax OAuth sign-in flows (global and China portal for --type oauth-cn).
func (signins) SignIns() []credentials.SignIn {
	global := minimaxcredentials.SignIn
	global.For = map[string]map[string]string{minimaxconfig.GlobalName: {}, minimaxconfig.CNName: {"region": "cn"}}
	return []credentials.SignIn{global, minimaxcredentials.SignInCN}
}
