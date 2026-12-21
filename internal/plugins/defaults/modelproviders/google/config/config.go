package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
)

const (
	Name  = "google"
	Title = "Google"
	// BaseURL is Google AI Studio's default API address.
	BaseURL    = "https://generativelanguage.googleapis.com/v1beta"
	BaseURLEnv = "GEMINI_BASE_URL"
)

const (
	GoogleAPIKeyEnv = "GOOGLE_API_KEY"
	GeminiAPIKeyEnv = "GEMINI_API_KEY"
)

// Account type values stored on Google accounts.
const (
	AccountType     = "account_type"
	TypeAPIKey      = "api-key"
	TypeCodeAssist  = "codeassist"
	TypeAntigravity = "antigravity"
	TypeVertex      = "vertex"
)

// Sign-in types accepted by auth add --type.
const (
	CodeAssistSignInType    = "codeassist"
	AntigravitySignInType   = "antigravity"
	AntigravityBorrowedType = "antigravity-local"
	ServiceAccountType      = "service-account"
	VertexIAMType           = "vertex-iam"
)

// Code Assist and Antigravity endpoints and program metadata.
const (
	CodeAssistBaseURL     = "https://cloudcode-pa.googleapis.com"
	CodeAssistBaseURLEnv  = "CODE_ASSIST_ENDPOINT"
	AntigravityBaseURL    = "https://daily-cloudcode-pa.googleapis.com"
	AntigravityBaseURLEnv = "CLOUD_CODE_URL"
	AntigravityProgram    = "Antigravity"
)

// FallbackVersion returns the Antigravity version used until release discovery succeeds.
func FallbackVersion() string { return embedded().FallbackVersion }

// FallbackChangelist returns the Antigravity changelist used until release discovery succeeds.
func FallbackChangelist() string { return embedded().FallbackChangelist }

// ReleaseManifest returns Google's public Hub updater manifest URL.
func ReleaseManifest() string { return embedded().ReleaseManifest }

// ClientID returns the embedded OAuth client ID for Code Assist and Antigravity.
func ClientID() string { return embedded().ClientID }

// ClientSecret returns the embedded OAuth client secret for Code Assist and Antigravity.
func ClientSecret() string { return embedded().ClientSecret }

// CallbackHost returns the host of the loopback redirect for Code Assist and Antigravity sign-in.
func CallbackHost() string { return embedded().CallbackHost }

// CallbackPort returns the port of the loopback redirect for Code Assist and Antigravity sign-in.
func CallbackPort() int { return embedded().CallbackPort }

// CallbackPath returns the path of the loopback redirect for Code Assist and Antigravity sign-in.
func CallbackPath() string { return embedded().CallbackPath }

// Scopes lists the OAuth scopes requested during Google Code Assist and Antigravity sign-in.
var Scopes = []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile", "https://www.googleapis.com/auth/aicode", "https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs"}

// Placeholders are synthetic project IDs indicating no real Google Cloud project.
var Placeholders = []string{"outside-of-project", "default-cli-project", "agy-sobi-project"}

// Code Assist and Antigravity provider setting keys.
const (
	// SignInFlow selects the OAuth method: auto, browser, or paste.
	SignInFlow = "sign_in_flow"
	// UseCredits enables spending Google AI credits after model quota exhaustion.
	UseCredits = "use_credits"
	// UserAgent overrides the default Antigravity User-Agent header.
	UserAgent = "user_agent"
)

// Vertex AI endpoints, account fields, and provider setting keys.
const (
	VertexBaseURL      = "https://aiplatform.googleapis.com"
	CredentialsPath    = "credentials_path"
	Project            = "project_id"
	Region             = "region"
	DefaultRegion      = "global"
	CredentialsPathEnv = "VERTEX_CREDENTIALS_PATH"
	ProjectEnv         = "VERTEX_PROJECT_ID"
	RegionEnv          = "VERTEX_REGION"
)

// KeyFile configures the service account JSON key file path for a Vertex AI account.
var KeyFile = config.Setting{Key: CredentialsPath, Title: "Service account key", About: "Google service account JSON key file.",
	Default: "", Path: &config.Path{Kind: config.PathFile, Exists: true}}

// AccountProject overrides the provider Google Cloud project ID for a single Vertex AI account.
var AccountProject = config.Setting{Key: Project, Title: "Account project", About: "Google Cloud project ID for this account.",
	Help: "Leave blank to fall back to the provider project or the project in the key file.", Default: "", Empty: true, Custom: true,
	Domain: &config.Domain{
		Domain:  "providers",
		Service: providerv1connect.ProviderServiceName,
		RPCs:    []string{"List", "Connect", "RemoveAccount", "Status"},
		Label:   "Providers",
	}}
