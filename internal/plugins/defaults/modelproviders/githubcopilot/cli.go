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

// The GitHub device code sign-in auth add runs for Copilot. With no --type, auth add offers it only at a terminal someone types in, and a
// script adds an API key. auth list notes that git also reads the GitHub token variables Copilot takes keys from
func (signins) SignIns() []credentials.SignIn {
	way := copilotcredentials.SignIn
	way.Attended = true
	way.Shared = map[string]string{githubcopilotconfig.GitHubTokenEnv: "also used by git", githubcopilotconfig.GHTokenEnv: "also used by git"}
	return []credentials.SignIn{way}
}
