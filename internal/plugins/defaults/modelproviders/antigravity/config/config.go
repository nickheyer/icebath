package config

// The kind of provider of a Google account signed in as Antigravity signs in, served by the Code Assist API on the account's plan
const (
	Name  = "antigravity"
	Title = "Antigravity Account (Google AI Pro / Ultra)"
	// The Code Assist address Antigravity's consumer accounts are served at
	BaseURL = "https://daily-cloudcode-pa.googleapis.com"
	// Variable that sets the address, as Antigravity's CLI reads it
	BaseURLEnv = "CLOUD_CODE_URL"
	// Program whose sign-in the kind's accounts use, as an account that borrows it names it
	Program = "Antigravity"
)

var (
	// Last known release, used only until discovery succeeds when no cached release is available
	FallbackVersion    = embedded.FallbackVersion
	FallbackChangelist = embedded.FallbackChangelist
	// Google's public Hub updater manifest; its ZIP contains the language server's build stamp
	ReleaseManifest = embedded.ReleaseManifest
)

// Antigravity's sign-in: its Google client, an installed program's whose secret is published with it, and the loopback redirect it is
// registered with
var (
	ClientID     = embedded.ClientID
	ClientSecret = embedded.ClientSecret
	CallbackHost = embedded.CallbackHost
	CallbackPort = embedded.CallbackPort
	CallbackPath = embedded.CallbackPath
)

// Scopes of Antigravity's sign-in
var Scopes = []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile", "https://www.googleapis.com/auth/aicode", "https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs"}

// Projects Google gives an Antigravity account that stand for none
var Placeholders = []string{"outside-of-project", "default-cli-project", "agy-sobi-project"}

// Settings of a provider, below its name
const (
	// How the account signs in: auto, browser or paste
	SignInFlow = "sign_in_flow"
	// Google Cloud project the account's requests are made in, empty for the one Google gives
	Project = "project"
	// Whether the plan's Google AI credits are spent once a model's quota runs out
	UseCredits = "use_credits"
	// User agent of the requests, empty for Antigravity's own
	UserAgent = "user_agent"
	// Text of the system instruction rewritten before it is sent, each as text => what it becomes
	PromptRewrites = "prompt_rewrites"
)

// Separator of a prompt rewrite's text and what it becomes
const RewriteArrow = " => "

// Ways to connect an account, as auth add --type names them
const (
	SignInType   = "oauth"
	BorrowedType = "antigravity"
)
