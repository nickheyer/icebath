package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := githubcopilotconfig.CopilotBaseURL
	return []provider.Spec{{
		Name:             githubcopilotconfig.CopilotName,
		Rank:             5,
		SignIn:           true,
		Shape:            shape,
		ReasoningPayload: reasoningPayload,
		RequestHeaders:   headers,
		Replay:           replay,
		RejectionHint:    rejectionHint,
		RefreshNotice:    refreshNotice,
		Route:            routeHook,
		DisplayName:      githubcopilotconfig.CopilotTitle,
		Description:      "GitHub Copilot via sign-in, token, or Copilot CLI",
		Settings: []config.Setting{
			{Key: providerconfig.Command, Title: "CLI command", About: "Executable started for Copilot CLI accounts.",
				Help: "Executable name on PATH or full path. Leave blank to use the default copilot binary.", Default: "", Advanced: true},
			{Key: providerconfig.Args, Title: "CLI arguments", About: "Command-line arguments for Copilot CLI accounts.",
				Help: "Arguments passed to the Copilot CLI in ACP mode.", Default: []string{},
				Split: config.SplitArgs, Entry: &config.Entry{Noun: "argument"}, Advanced: true},
		},
		Account: []config.Setting{{Key: providerconfig.APIKeyField, Title: "GitHub token", About: "GitHub token with Copilot access.",
			Help: "A GitHub token starts with gho_, github_pat_ or ghu_.", Default: "", Secret: true, Custom: true,
			Domain: &config.Domain{
				Domain:  "providers",
				Service: providerv1connect.ProviderServiceName,
				RPCs:    []string{"List", "Connect", "KeepKey", "RemoveAccount"},
				Label:   "Providers",
			}}},
		BaseURL:               base,
		BaseURLEnv:            githubcopilotconfig.CopilotBaseURLEnv,
		ModelsURL:             provider.ModelsURL(base),
		Mode:                  provider.ModeChatCompletions,
		Auth:                  provider.AuthAPIKey,
		KeyEnv:                []string{githubcopilotconfig.CopilotTokenEnv, githubcopilotconfig.GHTokenEnv, githubcopilotconfig.GitHubTokenEnv},
		Aliases:               []string{"github-copilot", "github-models", "github-model", "github"},
		Aggregator:            true,
		VisionToolMessages:    true,
		ProcessCommand:        "copilot",
		ProcessArgs:           []string{"--acp", "--stdio"},
		ProcessCommandEnvVars: []string{"ICEBATH_COPILOT_ACP_COMMAND", "COPILOT_CLI_PATH"},
		ProcessArgsEnvVar:     "ICEBATH_COPILOT_ACP_ARGS",
		ModelsDevID:           "github-copilot",
		Hostnames:             []string{"githubcopilot.com", "models.github.ai"},
		AmbientCredentials:    true,
		AccountCard: map[string]string{
			"name":        "GitHub Copilot",
			"cli_command": "copilot login",
			"install":     "npm install -g @github/copilot",
			"docs_url":    "https://docs.github.com/en/copilot",
		},
		MetadataHostnames:                []string{"models.inference.ai.azure.com"},
		MessageCarrierOpaque:             "reasoning_opaque",
		MessageCarrierText:               "reasoning_text",
		ReplaysToolCallSignatures:        true,
		ResponsesDropReplayItemIDs:       true,
		ResponsesOmitPromptCacheKey:      true,
		ResponsesIssuer:                  "github_responses",
		ResponsesDistrustCompletedStatus: true,
		ResponsesNoNativeCompaction:      true,
		ResponsesReasoningFromProfile:    true,
	}}
}

// routeHook switches Copilot between the HTTP API and the local Copilot CLI over ACP.
func routeHook(route provider.Route, _ config.View) provider.Route {
	if route.Mode == provider.ModeACP {
		if route.BaseURL == "" || route.BaseURL == githubcopilotconfig.CopilotBaseURL {
			route.BaseURL = githubcopilotconfig.ACPBaseURL
			route.Address = provider.Written{As: route.BaseURL, Read: route.BaseURL}
		}
		route.Auth = provider.AuthOAuth
		route.Headers = nil
		if route.Resolved != nil {
			resolved := *route.Resolved
			resolved.Mode = provider.ModeACP
			resolved.Auth = provider.AuthOAuth
			resolved.BaseURL = route.BaseURL
			resolved.ModelsURL = provider.ModelsURL(route.BaseURL)
			route.Resolved = &resolved
		}
		return route
	}
	if route.Resolved != nil {
		resolved := *route.Resolved
		resolved.ProcessCommand = ""
		resolved.ProcessArgs = nil
		resolved.ProcessCommandEnvVars = nil
		resolved.ProcessArgsEnvVar = ""
		route.Resolved = &resolved
	}
	return route
}
