package provider

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	geminicliconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/config"
	geminiclicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/credentials"
	geminiclimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Setting that spends the plan's Google AI credits once a model's quota runs out
const UseCredits = "use_credits"

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:                      geminicliconfig.Name,
		SignIn:                    true,
		DisplayName:               geminicliconfig.Title,
		Description:               "Google's Gemini models through your Google AI Pro or Ultra plan, signed in as Gemini CLI signs in",
		SignupURL:                 "https://one.google.com/about/google-ai-plans/",
		BaseURL:                   geminicliconfig.BaseURL,
		BaseURLEnv:                geminicliconfig.BaseURLEnv,
		Mode:                      provider.ModeGeminiNative,
		Auth:                      provider.AuthOAuth,
		Aliases:                   []string{"google-gemini-cli", "gemini-code-assist", "code-assist", "gemini-oauth"},
		VisionToolMessages:        true,
		ReplaysToolCallSignatures: true,
		ModelsDevID:               "google",
		Included:                  true,
		ModelLimits:               true,
		ExtraBody:                 extraBody,
		RequestHeaders:            headers,
		AccountUsage:              accountUsage,
		Assist:                    &provider.Assist{Shape: shape, Count: count},
		Settings: []config.Setting{
			{Key: geminicliconfig.SignInFlow, Title: "Sign-in method", About: "How you sign in to your Google account.",
				Help: "Automatic uses a browser on this computer when one can open here, and a code to paste otherwise.", Default: codeassist.FlowAuto,
				Options: config.Options(
					config.Option{Value: codeassist.FlowAuto, Title: "Automatic", About: "A browser on this computer when possible"},
					config.Option{Value: codeassist.FlowBrowser, Title: "Browser", About: "A browser on this computer comes back to icebath"},
					config.Option{Value: codeassist.FlowPaste, Title: "Code", About: "Sign in anywhere and paste the code Google shows"})},
			{Key: geminicliconfig.Project, Title: "Project", About: "Google Cloud project for requests.",
				Help: "Leave empty to use the one Google gives your account. Workspace and Google Cloud accounts need one of their own.", Default: "",
				Empty: true, Env: geminicliconfig.ProjectEnv},
			{Key: UseCredits, Title: "AI credits", About: "Spend your plan's Google AI credits once a model's quota runs out.",
				Help: "Only models Google lets credits pay for spend them.", Default: false},
		},
		Account: codeassist.AccountSettings(),
	}}
}

// extraBody returns the request's thinking config in the native API's camel case
func extraBody(call *provider.Call) map[string]any {
	if thinking := provider.GeminiThinking(call.Facts, call.Ask); thinking != nil {
		return map[string]any{"thinking_config": thinking}
	}
	return nil
}

// headers names Gemini CLI and the request's model in its user agent, as Gemini CLI does
func headers(call *provider.Call) map[string]string {
	return map[string]string{"User-Agent": geminiclicredentials.UserAgent(geminiclimodels.Wire(call.Model))}
}

// shape makes a request Gemini CLI's: the id Code Assist serves its model under, the ids of its prompt and its session, and the plan's
// credits when the provider spends them
func shape(call *provider.Call, envelope, request map[string]any) {
	model, _ := envelope["model"].(string)
	envelope["model"] = geminiclimodels.Wire(model)
	session := strings.TrimSpace(call.SessionID)
	if session == "" {
		session = uuid.NewString()
	}
	request["session_id"] = session
	envelope["user_prompt_id"] = session + "########" + strs.Random(8)
	if call.Settings.GetBool(UseCredits) {
		envelope["enabled_credit_types"] = []string{codeassist.OneCredits}
	}
}

// count sends Gemini CLI's count of a request: its contents under the model Code Assist serves it as
func count(_ *provider.Call, request map[string]any) {
	for key := range request {
		if key != "model" && key != "contents" {
			delete(request, key)
		}
	}
}

// accountUsage reads the account's quota of each model and the plan it is on
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if strings.TrimSpace(route.APIKey) == "" || route.Project == "" {
		return nil, nil
	}
	api := geminiclicredentials.API(route.BaseURL)
	buckets, err := api.Quota(ctx, cfg.Getenv, route.APIKey, route.Project)
	if err != nil {
		return nil, err
	}
	plan, credits := api.Plan(ctx, cfg, route)
	return codeassist.Usage(route.Provider, plan, codeassist.BucketLimits(buckets), credits), nil
}
