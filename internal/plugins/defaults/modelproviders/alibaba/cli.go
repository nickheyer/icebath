package alibaba

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	alibabacredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns returns the Alibaba Cloud Coding Plan, Token Plan, Qwen OAuth, and Qwen CLI sign-in flows.
func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{alibabacredentials.CodingPlan, alibabacredentials.TokenPlan, alibabacredentials.QwenOAuth, alibabacredentials.QwenCLI}
}
