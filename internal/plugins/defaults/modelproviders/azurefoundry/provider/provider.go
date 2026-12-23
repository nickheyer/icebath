package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// modes lists the Azure Foundry sign-in methods.
var modes = []config.Option{
	{Value: azurefoundryconfig.APIKey, Title: "API key"},
	{Value: azurefoundryconfig.EntraID, Title: "Entra ID"},
}

// deployments lists the Azure Foundry deployment billing types.
var deployments = []config.Option{
	{Value: azurefoundryconfig.Global, Title: "Global standard", About: "Billed at Global standard rates"},
	{Value: azurefoundryconfig.ZoneUS, Title: "Data Zone US", About: "Billed at US Data Zone rates"},
	{Value: azurefoundryconfig.ZoneEU, Title: "Data Zone EU", About: "Billed at EU Data Zone rates"},
	{Value: azurefoundryconfig.Regional, Title: "Regional standard", About: "Billed at regional standard rates"},
}

// specs holds the registry whose declared endpoints tell a Messages address apart.
type specs struct {
	registry *provider.Registry
}

func Register(registry *provider.Registry) {
	registry.Register(specs{registry: registry})
}

func (s specs) Specs() []provider.Spec {
	base := azurefoundryconfig.BaseURL
	return []provider.Spec{{
		Name:               azurefoundryconfig.Name,
		Wording:            wording,
		DisplayName:        azurefoundryconfig.Title,
		Description:        "Models in your Azure Foundry project, with an API key or Entra ID",
		SignupURL:          "https://ai.azure.com/",
		BaseURL:            base,
		BaseURLEnv:         azurefoundryconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyHeader:          provider.KeyAPIKey,
		KeyEnv:             []string{azurefoundryconfig.APIKeyEnv},
		Aliases:            []string{"azure", "azure-ai-foundry", "azure-ai"},
		VisionToolMessages: true,
		ModelsDevID:        "azure",
		Resolve:            s.resolve,
		// Bills at the tier named in response service_tier; Flex is 50% off Standard per Azure docs (Dec 1, 2026) and Retail Prices meters.
		TierShares:  map[string]string{"flex": "0.5"},
		PriceSource: Prices,
		// Azure's Responses API rejects encrypted reasoning across prior replies and after tool results on all Azure endpoints.
		Hostnames: []string{"openai.azure.com", "services.ai.azure.com", "openai.azure.us", "services.ai.azure.us", "openai.azure.cn",
			"services.ai.azure.cn"},
		ResponsesNewestReasoning:  true,
		ResponsesToolReasoningOff: true,
		// Azure's Anthropic API requires the api-version query parameter and the 1M-context beta header.
		MessagesAPIVersion:      "2025-04-15",
		MessagesLongContextBeta: true,
		Settings: []config.Setting{
			{Key: azurefoundryconfig.AuthMode, Title: "Sign-in method", About: "How icebath signs in to Azure Foundry.", Default: azurefoundryconfig.APIKey,
				Options: config.Options(modes...)},
			{Key: azurefoundryconfig.Deployment, Title: "Deployment type", About: "Sets the price of requests to your deployments.",
				Help: "Leave empty to use the type your deployment list states, or Global standard.", Default: "", Empty: true,
				Options: config.Options(deployments...)},
			{Key: azurefoundryconfig.Region, Title: "Azure region", About: "Region of your Foundry resource, such as eastus2.",
				Help:    "Sets which regional and Data Zone prices apply. Leave empty to use East US 2, or West Europe for Data Zone EU.",
				Default: "", Empty: true, Advanced: true},
			{Key: azurefoundryconfig.EntraScope, Title: "Entra scope", About: "Token scope requested from Microsoft Entra ID.",
				Default: azurefoundryconfig.DefaultScope, Advanced: true},
		},
		Account: []config.Setting{
			{Key: azurefoundryconfig.AuthMode, Title: "Sign-in method", About: "How this account signs in to Azure Foundry.",
				Help: "Leave empty to inherit the provider setting.", Default: "", Empty: true,
				Options: config.Options(modes...)},
			{Key: azurefoundryconfig.TenantID, Title: "Tenant ID", About: "The service principal's Microsoft Entra tenant.",
				Help: "Leave empty to read AZURE_TENANT_ID.", Default: "", Empty: true},
			{Key: azurefoundryconfig.ClientID, Title: "Client ID", About: "App ID for the service principal or managed identity.",
				Help: "Leave empty to read AZURE_CLIENT_ID.", Default: "", Empty: true},
			{Key: azurefoundryconfig.ClientSecret, Title: "Client secret", About: "Your client secret for the service principal.", Default: "",
				Secret: true},
			azurefoundryconfig.CertificateFile,
			{Key: azurefoundryconfig.CertificatePassword, Title: "Certificate password", About: "Your password for the certificate file.",
				Default: "", Secret: true},
		},
	}}
}

// resolve selects the Anthropic Messages API when configured or when a provider kind declares the URL a Messages address.
func (s specs) resolve(spec provider.Spec, _ config.View) provider.Spec {
	if spec.Mode == provider.ModeAnthropicMessages || s.registry.Claim(spec.BaseURL).Mode == provider.ModeAnthropicMessages {
		spec.Mode = provider.ModeAnthropicMessages
	}
	// Azure OpenAI chat completions expects the output token cap in max_completion_tokens.
	if httpx.BaseHostMatches(spec.BaseURL, "openai.azure.com") {
		spec.CapField = "max_completion_tokens"
	}
	return spec
}

// wording declares the content filter refusal Azure's servers send.
var wording = []provider.Wording{{Reason: provider.ReasonContentPolicy, Phrases: []string{"responsibleaipolicyviolation"}}}
