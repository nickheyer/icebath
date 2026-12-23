package provider

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	acpagentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

// Specs registers the ACP agent provider, which spawns a local Agent Client Protocol executable per request.
func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        acpagentconfig.Name,
		DisplayName: acpagentconfig.Title,
		Description: "Local coding agent using the Agent Client Protocol",
		BaseURL:     acpagentconfig.MarkerURL,
		Mode:        provider.ModeACP,
		Auth:        provider.AuthOAuth,
		Aliases:     []string{"acp-agent", "agent-client-protocol"},
		Settings: []config.Setting{
			{Key: providerconfig.Command, Title: "Command", About: "Executable started for each request.",
				Help:    "Executable name on PATH or full path. Must communicate via ACP over stdin and stdout.",
				Default: ""},
			{Key: providerconfig.Args, Title: "Arguments", About: "Command-line arguments for the executable.",
				Help: "Include any flags the executable needs for ACP mode.", Default: []string{},
				Split: config.SplitArgs, Entry: &config.Entry{Noun: "argument"}},
			{Key: acpagentconfig.SignInFiles, Title: "Sign-in files", About: "Files storing authentication state for this agent.",
				Help:    "Model lists refresh when these files change. Use full paths or ~ for home.",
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
