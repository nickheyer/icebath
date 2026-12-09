package provider

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	acpagentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

// A coding agent on this computer as a provider: any program that speaks the Agent Client Protocol on its standard streams, started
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
				Help:    "A program on your PATH, or its full path. It must speak the Agent Client Protocol over standard input and output.",
				Default: ""},
			{Key: providerconfig.Args, Title: "Arguments", About: "Command-line arguments for the program.",
				Help: "Include any arguments the program needs to speak the protocol.", Default: []string{},
				Split: config.SplitArgs, Entry: &config.Entry{Noun: "argument"}},
			{Key: acpagentconfig.SignInFiles, Title: "Sign-in files", About: "Files where the program keeps your sign-in.",
				Help: "When one of these files changes, the models the program offers are read again. " +
					"Write each path in full, or from the home folder with ~.",
				Default: []string{}, Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile}, Split: config.SplitLines},
		},
		Resolve: func(spec provider.Spec, settings config.View) provider.Spec {
			var files []string
			for _, file := range settings.GetStringSlice(acpagentconfig.SignInFiles) {
				if file = strings.TrimSpace(file); file != "" && !slices.Contains(files, file) {
					files = append(files, file)
				}
			}
			spec.CatalogFiles = files
			return spec
		},
		AccountCard: map[string]string{"name": acpagentconfig.Title, "flow": "external"},
	}}
}
