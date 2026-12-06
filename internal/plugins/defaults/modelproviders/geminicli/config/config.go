package config

// The kind of provider of a Google account signed in as Gemini CLI signs in, served by Google's Code Assist API on the account's plan
const (
	Name    = "gemini-cli"
	Title   = "Gemini CLI Account (Google AI Pro / Ultra)"
	BaseURL = "https://cloudcode-pa.googleapis.com"
	// Variable that sets the address of the Code Assist API, as Gemini CLI reads it
	BaseURLEnv = "CODE_ASSIST_ENDPOINT"
	// Program whose sign-in the kind's accounts use, as an account that borrows it names it
	Program = "Gemini CLI"
	// Release of Gemini CLI whose requests icebath's follow
	Version = "0.71.0"
)

// Gemini CLI's sign-in: its Google client, an installed program's whose secret is published with it, its scopes, its loopback redirect and
// the page of Google's that shows a code to paste
const (
	ClientID     = "681255809395-oo8ft2oprdrnp9e3aqf6av3hmdib135j.apps.googleusercontent.com"
	ClientSecret = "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"
	CallbackPath = "/oauth2callback"
	CodePage     = "https://codeassist.google.com/authcode"
)

// Scopes of Gemini CLI's sign-in
var Scopes = []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile"}

// Settings of a provider, below its name
const (
	// How the account signs in: auto, browser or paste
	SignInFlow = "sign_in_flow"
	// Google Cloud project the account's requests are made in, empty for the one Google gives
	Project = "project"
)

// Variables that name the Google Cloud project, as Gemini CLI reads them
var ProjectEnv = []string{"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_PROJECT_ID"}

// Ways to connect an account, as auth add --type names them
const (
	SignInType   = "oauth"
	BorrowedType = "gemini-cli"
)
