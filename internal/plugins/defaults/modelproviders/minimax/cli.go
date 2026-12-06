package minimax

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	minimaxcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// The MiniMax sign-ins auth add runs, the China portal's for minimax-cn or --type oauth-cn
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{minimaxcredentials.SignIn, minimaxcredentials.SignInCN}
}
