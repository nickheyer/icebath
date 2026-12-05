package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := githubcopilotconfig.CopilotBaseURL
	acpBase := githubcopilotconfig.ACPBaseURL
	return []provider.Spec{{
		Name:             githubcopilotconfig.CopilotName,
		SignIn:           true,
		Shape:            shape,
		ReasoningPayload: reasoningPayload,
		RequestHeaders:   headers,
		Replay:           replay,
		RejectionHint:    rejectionHint,
		RefreshNotice:    refreshNotice,
		DisplayName:      githubcopilotconfig.CopilotTitle,
		Rank:             5,
		Description:      "Your Copilot plan's models, with a GitHub sign-in or token",
		Account: []config.Setting{{Key: providerconfig.APIKeyField, Title: "GitHub token", About: "Your GitHub token for an account with Copilot.",
			Help: "A GitHub token starts with gho_, github_pat_ or ghu_.", Default: "", Secret: true}},
		BaseURL:                          base,
		BaseURLEnv:                       githubcopilotconfig.CopilotBaseURLEnv,
		ModelsURL:                        provider.ModelsURL(base),
		Mode:                             provider.ModeChatCompletions,
		Auth:                             provider.AuthAPIKey,
		KeyEnv:                           []string{githubcopilotconfig.CopilotTokenEnv, githubcopilotconfig.GHTokenEnv, githubcopilotconfig.GitHubTokenEnv},
		Aliases:                          []string{"github-copilot", "github-models", "github-model", "github"},
		Aggregator:                       true,
		VisionToolMessages:               true,
		ModelsDevID:                      "github-copilot",
		Hostnames:                        []string{"githubcopilot.com", "models.github.ai"},
		AmbientCredentials:               true,
		AccountCard:                      map[string]string{"name": "GitHub Copilot", "docs_url": "https://docs.github.com/en/copilot"},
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
	}, {
		Name:                  githubcopilotconfig.ACPName,
		DisplayName:           githubcopilotconfig.ACPTitle,
		Description:           "Your Copilot plan through the Copilot CLI on this computer",
		BaseURL:               acpBase,
		BaseURLEnv:            githubcopilotconfig.ACPBaseURLEnv,
		ModelsURL:             provider.ModelsURL(acpBase),
		Mode:                  provider.ModeACP,
		Auth:                  provider.AuthOAuth,
		Aliases:               []string{"github-copilot-acp", "copilot-acp-agent"},
		VisionToolMessages:    true,
		ProcessCommand:        "copilot",
		ProcessArgs:           []string{"--acp", "--stdio"},
		ProcessCommandEnvVars: []string{"ICEBATH_COPILOT_ACP_COMMAND", "COPILOT_CLI_PATH"},
		ProcessArgsEnvVar:     "ICEBATH_COPILOT_ACP_ARGS",
		ModelsDevID:           "github-copilot",
		AccountCard: map[string]string{"name": "GitHub Copilot (ACP)", "flow": "external", "cli_command": "copilot login",
			"install": "npm install -g @github/copilot", "docs_url": "https://docs.github.com/en/copilot"},
	}}
}
