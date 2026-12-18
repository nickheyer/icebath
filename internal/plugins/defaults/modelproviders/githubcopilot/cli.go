package githubcopilot

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	copilotcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
)

type signins struct{}

func registerCli(registry *providercli.Registry) {
	registry.Register(signins{})
}

// SignIns registers the attended GitHub device-code sign-in flow and the Copilot CLI program account.
func (signins) SignIns() []credentials.SignIn {
	way := copilotcredentials.SignIn
	way.Attended = true
	way.Shared = map[string]string{githubcopilotconfig.GitHubTokenEnv: "also used by git", githubcopilotconfig.GHTokenEnv: "also used by git"}
	return []credentials.SignIn{way, copilotcredentials.Program}
}
