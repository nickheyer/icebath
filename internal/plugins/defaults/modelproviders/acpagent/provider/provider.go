package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	acpagentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

// A coding agent of this computer as a provider: any program that speaks the Agent Client Protocol on its standard streams, started
// for each request with the arguments the user gives. The program keeps its own sign-in and picks among its own models
func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        acpagentconfig.Name,
		DisplayName: acpagentconfig.Title,
		Description: "A coding agent on this computer that speaks the Agent Client Protocol",
		BaseURL:     acpagentconfig.MarkerURL,
		Mode:        provider.ModeACP,
		Auth:        provider.AuthOAuth,
		Aliases:     []string{"acp-agent", "agent-client-protocol"},
		Settings: []config.Setting{
			{Key: providerconfig.Command, Title: "Command", About: "Program started for each request.",
				Help: "A program on your PATH, such as gemini, or its full path. It must speak the Agent Client Protocol over standard " +
					"input and output.", Default: ""},
			{Key: providerconfig.Args, Title: "Arguments", About: "Command-line arguments for the program.",
				Help: "Arguments that turn on the protocol, such as --experimental-acp for the Gemini CLI.", Default: []string{},
				Split: config.SplitArgs, Entry: &config.Entry{Noun: "argument"}},
		},
		AccountCard: map[string]string{"name": acpagentconfig.Title, "flow": "external"},
	}}
}
