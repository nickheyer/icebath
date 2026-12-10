package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// modes lists the Azure Foundry sign-in methods.
var modes = []config.Option{
	{Value: azurefoundryconfig.APIKey, Title: "API key"},
	{Value: azurefoundryconfig.EntraID, Title: "Entra ID"},
}

// deployments lists the deployment types. Azure bills each type at its own meters.
var deployments = []config.Option{
	{Value: azurefoundryconfig.Global, Title: "Global standard", About: "Billed at the Global meters"},
	{Value: azurefoundryconfig.ZoneUS, Title: "Data Zone US", About: "Billed at a US region's Data Zone meters"},
	{Value: azurefoundryconfig.ZoneEU, Title: "Data Zone EU", About: "Billed at an EU region's Data Zone meters"},
	{Value: azurefoundryconfig.Regional, Title: "Regional standard", About: "Billed at the regional meters"},
}

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := azurefoundryconfig.BaseURL
	return []provider.Spec{{
		Name:               azurefoundryconfig.Name,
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
		Resolve:            resolve,
		// A request bills at the tier its answer's service_tier names. Flex is half the standard price: "Flex input and output tokens
		// receive a 50% discount compared with the corresponding Standard token rates"
		// (learn.microsoft.com/en-us/azure/foundry/openai/how-to/flex-processing, fetched Dec 1, 2026). The Azure Retail Prices API's flex
		// meters agree
		TierShares:  map[string]string{"flex": "0.5"},
		PriceSource: Prices,
		// Azure's Responses API refuses encrypted reasoning from more than one earlier reply ("Conflicting authenticated continuation
		// identities") and refuses it after tool results, at the resource and the project addresses alike, in every Azure cloud
		Hostnames: []string{"openai.azure.com", "services.ai.azure.com", "openai.azure.us", "services.ai.azure.us", "openai.azure.cn",
			"services.ai.azure.cn"},
		ResponsesNewestReasoning:  true,
		ResponsesToolReasoningOff: true,
		// Azure's Anthropic API takes the api-version query and gates the 1M window behind its beta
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
				Help: "Leave empty to use the provider's value.", Default: "", Empty: true,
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

// resolve returns the kind for one provider. An endpoint with an Anthropic path in its address, or with the Anthropic Messages API set in
// its API setting, uses that API for every deployment. Every other endpoint uses the API that the deployment list gives each deployment.
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if spec.Mode == provider.ModeAnthropicMessages || provider.ModeForURL(spec.BaseURL) == provider.ModeAnthropicMessages {
		spec.Mode = provider.ModeAnthropicMessages
	}
	// Azure OpenAI's chat completions API reads the output cap from max_completion_tokens for every model
	if httpx.BaseHostMatches(spec.BaseURL, "openai.azure.com") {
		spec.CapField = "max_completion_tokens"
	}
	return spec
}
