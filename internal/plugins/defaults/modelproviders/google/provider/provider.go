package provider

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/codeassist"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

type specs struct{}

// endpoints claims native AI Studio and Vertex AI addresses as serving only generateContent, and rewrites Vertex AI addresses into their
// native base while leaving OpenAI-compatible paths unclaimed.
var endpoints = []provider.Endpoint{
	{Match: googleconfig.Studio, Mode: provider.ModeGeminiNative, Only: true},
	{Match: googleconfig.VertexOwn, Mode: provider.ModeGeminiNative, Only: true},
	{Match: googleconfig.VertexHosted, Base: googleconfig.VertexBase},
}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := googleconfig.BaseURL
	account := []config.Setting{
		providerconfig.APIKey(),
		{Key: googleconfig.AccountType, Title: "Account type", About: "Google authentication method for this account.",
			Default: googleconfig.TypeAPIKey, Internal: true},
		googleconfig.KeyFile,
		googleconfig.AccountProject,
	}
	account = slices.Concat(account, codeassist.AccountSettings())
	return []provider.Spec{{
		Name:                      googleconfig.Name,
		Wording:                   wording,
		SignIn:                    true,
		ExtraBody:                 extraBody,
		RequestHeaders:            requestHeaders,
		Resolve:                   resolve,
		Route:                     routeHook,
		AccountUsage:              accountUsage,
		ReplaysToolCallSignatures: true,
		DisplayName:               googleconfig.Title,
		Description:               "Google AI Studio, Code Assist, Antigravity, and Vertex AI",
		SignupURL:                 "https://aistudio.google.com/app/apikey",
		BaseURL:                   base,
		BaseURLEnv:                googleconfig.BaseURLEnv,
		ModelsURL:                 provider.ModelsURL(base),
		Mode:                      provider.ModeChatCompletions,
		Auth:                      provider.AuthAPIKey,
		KeyHeader:                 provider.KeyGoogAPIKey,
		KeyEnv:                    []string{googleconfig.GoogleAPIKeyEnv, googleconfig.GeminiAPIKeyEnv},
		Aliases:                   []string{"google-ai-studio", "google-cloud"},
		VisionToolMessages:        true,
		ModelsDevID:               "google",
		ListPrices:                "googleapis.com",
		Hostnames:                 []string{googleconfig.CodeAssistHost, googleconfig.AntigravityHost},
		Claims:                    googleconfig.VertexDomain,
		Endpoints:                 endpoints,
		Billing:                   []provider.Billing{{Label: "Google AI", URL: "https://aistudio.google.com/app/billing"}},
		Codes: map[string]provider.Reason{
			"unavailable":       provider.ReasonOverloaded,
			"deadline_exceeded": provider.ReasonTimeout,
			"internal":          provider.ReasonServerError,
		},
		Settings: []config.Setting{
			{Key: googleconfig.Project, Title: "Project", About: "Google Cloud project ID for Vertex AI and Code Assist.",
				Help: "Leave blank to use the project from your credentials.", Default: "", Empty: true, Env: []string{googleconfig.ProjectEnv}},
			{Key: googleconfig.Region, Title: "Region", About: "Google Cloud region for Vertex AI requests.",
				Help: "Global lets Google route requests to an available region.", Default: googleconfig.DefaultRegion,
				Env: []string{googleconfig.RegionEnv}, Options: regions},
			{Key: googleconfig.SignInFlow, Title: "Sign-in method", About: "How to sign in to your Google account.",
				Help:    "Automatic opens your browser when it can come back to icebath and falls back to pasting the redirect URL.",
				Default: codeassist.FlowAuto, Options: config.Options(
					config.Option{Value: codeassist.FlowAuto, Title: "Automatic", About: "Open your browser when it can come back to icebath"},
					config.Option{Value: codeassist.FlowBrowser, Title: "Browser", About: "Open your browser and wait for it to come back"},
					config.Option{Value: codeassist.FlowPaste, Title: "Paste", About: "Sign in elsewhere and paste the redirect URL"})},
			{Key: googleconfig.UseCredits, Title: "AI credits", About: "Spend Google AI credits when a model quota runs out.",
				Help: "Applies only to models eligible for Google AI credit billing.", Default: false},
			{Key: googleconfig.UserAgent, Title: "User agent", About: "User-Agent header for Antigravity requests.",
				Help:    "Leave blank to detect the latest Antigravity release automatically. Explicit values apply to API and sign-in calls.",
				Default: "", Empty: true, Advanced: true},
		},
		Account: account,
	}}
}

// wording declares how Google's servers refuse an invalid key with HTTP 400: in the message, and as an ErrorInfo reason.
var wording = []provider.Wording{{
	Reason:  provider.ReasonAuth,
	Phrases: []string{"api key not valid", "api_key_invalid"},
	Details: []string{"API_KEY_INVALID"},
}}
