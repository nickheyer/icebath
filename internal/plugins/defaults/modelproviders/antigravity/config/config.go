package config

// Antigravity provider metadata for Google accounts served by the Code Assist API.
const (
	Name  = "antigravity"
	Title = "Antigravity Account (Google AI Pro / Ultra)"
	// BaseURL is the Code Assist API URL for consumer accounts.
	BaseURL = "https://daily-cloudcode-pa.googleapis.com"
	// BaseURLEnv overrides BaseURL via environment variable.
	BaseURLEnv = "CLOUD_CODE_URL"
	// Program is the external program name for borrowed credentials.
	Program = "Antigravity"
)

var (
	// FallbackVersion and FallbackChangelist are used until release discovery succeeds.
	FallbackVersion    = embedded.FallbackVersion
	FallbackChangelist = embedded.FallbackChangelist
	// ReleaseManifest is Google's public Hub updater manifest URL.
	ReleaseManifest = embedded.ReleaseManifest
)

// Antigravity's embedded OAuth client and loopback redirect configuration.
var (
	ClientID     = embedded.ClientID
	ClientSecret = embedded.ClientSecret
	CallbackHost = embedded.CallbackHost
	CallbackPort = embedded.CallbackPort
	CallbackPath = embedded.CallbackPath
)

// Scopes lists the OAuth scopes requested during Antigravity sign-in.
var Scopes = []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile", "https://www.googleapis.com/auth/aicode", "https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs"}

// Placeholders are synthetic project IDs indicating no real GCP project.
var Placeholders = []string{"outside-of-project", "default-cli-project", "agy-sobi-project"}

// Provider configuration keys.
const (
	// SignInFlow selects the OAuth method: auto, browser, or paste.
	SignInFlow = "sign_in_flow"
	// Project sets the Google Cloud project ID for requests.
	Project = "project"
	// UseCredits enables spending Google AI credits after model quota exhaustion.
	UseCredits = "use_credits"
	// UserAgent overrides the default Antigravity User-Agent header.
	UserAgent = "user_agent"
	// PromptRewrites lists system prompt text replacements formatted as "from => to".
	PromptRewrites = "prompt_rewrites"
)

// RewriteArrow separates the search and replacement strings in a prompt rewrite rule.
const RewriteArrow = " => "

// Sign-in types accepted by auth add --type.
const (
	SignInType   = "oauth"
	BorrowedType = "antigravity"
)
