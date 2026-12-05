package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Name    = "azure-foundry"
	Title   = "Azure Foundry"
	BaseURL = ""
)

const (
	APIKeyEnv  = "AZURE_FOUNDRY_API_KEY"
	BaseURLEnv = "AZURE_FOUNDRY_BASE_URL"
)

// These are provider setting keys, below the provider's name. An account can set AuthMode too, and the account's value then wins.
// Deployment is the provider's deployment type and Region is its resource's Azure region. Together they pick the Azure Retail Prices API
// meters for the provider's requests.
const (
	AuthMode   = "auth_mode"
	EntraScope = "entra_scope"
	Deployment = "deployment"
	Region     = "region"
)

// APIKey and EntraID are the AuthMode setting's values.
const (
	APIKey  = "api_key"
	EntraID = "entra_id"
)

// These are the Deployment setting's values: Global standard, Data Zone standard in the United States or in the European Union, and
// Regional standard. Azure bills each type at its own meters.
const (
	Global   = "global_standard"
	ZoneUS   = "data_zone_us"
	ZoneEU   = "data_zone_eu"
	Regional = "regional_standard"
)

// DefaultScope is Azure AI Foundry's Entra token scope and the default scope.
const DefaultScope = "https://ai.azure.com/.default"

// These are the account fields for an account with its own service principal. Each field replaces the AZURE_ variable with the same
// meaning.
const (
	TenantID            = "tenant_id"
	ClientID            = "client_id"
	ClientSecret        = "client_secret"
	CertificatePath     = "certificate_path"
	CertificatePassword = "certificate_password"
)

// CertificateFile is the account field for the service principal's certificate file. The account saves the file's absolute path.
var CertificateFile = config.Setting{Key: CertificatePath, Title: "Certificate", About: "PEM or PFX certificate for the service principal.",
	Help: "Leave empty to use AZURE_CLIENT_CERTIFICATE_PATH.", Default: "", Empty: true, Path: &config.Path{Kind: config.PathFile, Exists: true}}
