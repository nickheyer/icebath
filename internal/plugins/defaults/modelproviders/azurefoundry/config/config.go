package config

import "github.com/lotekrelay/icebath/v2/internal/config"

const (
	Name    = "azure-foundry"
	Title   = "Azure Foundry"
	BaseURL = ""
)

const (
	APIKeyEnv  = "AZURE_FOUNDRY_API_KEY"
	BaseURLEnv = "AZURE_FOUNDRY_BASE_URL"
)

// Provider setting keys under the provider configuration. Accounts may override AuthMode.
// Deployment and Region select the Azure Retail Prices API meters for billing.
const (
	AuthMode   = "auth_mode"
	EntraScope = "entra_scope"
	Deployment = "deployment"
	Region     = "region"
)

// AuthMode setting values.
const (
	APIKey  = "api_key"
	EntraID = "entra_id"
)

// Deployment setting values corresponding to Azure billing meter tiers.
const (
	Global   = "global_standard"
	ZoneUS   = "data_zone_us"
	ZoneEU   = "data_zone_eu"
	Regional = "regional_standard"
)

// DefaultScope is the default Microsoft Entra token scope for Azure AI Foundry.
const DefaultScope = "https://ai.azure.com/.default"

// Account field keys for a dedicated service principal, overriding the corresponding AZURE_* environment variables.
const (
	TenantID            = "tenant_id"
	ClientID            = "client_id"
	ClientSecret        = "client_secret"
	CertificatePath     = "certificate_path"
	CertificatePassword = "certificate_password"
)

// CertificateFile defines the account field for the service principal certificate file path.
var CertificateFile = config.Setting{Key: CertificatePath, Title: "Certificate", About: "PEM or PFX certificate for the service principal.",
	Help: "Leave empty to use AZURE_CLIENT_CERTIFICATE_PATH.", Default: "", Empty: true, Path: &config.Path{Kind: config.PathFile, Exists: true}}
