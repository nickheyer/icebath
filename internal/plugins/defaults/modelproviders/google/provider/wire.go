package provider

import (
	"cmp"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/codeassist"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	googlecredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

var (
	codeAssistConfig  = &provider.Assist{Base: codeassist.Base}
	antigravityAssist = &provider.Assist{Shape: shape, Thinking: signs, Tools: tools, Plain: true, Base: codeassist.Base}
)

// compatible reports whether base points to AI Studio's OpenAI-compatible address.
func compatible(base string) bool {
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(base), "/"))
	return strings.Contains(normalized, googleconfig.StudioHost) && strings.HasSuffix(normalized, "/openai")
}

// resolve configures static provider defaults for the configured BaseURL.
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	switch {
	case googleconfig.Studio(spec.BaseURL):
		spec.Mode = provider.ModeGeminiNative
		spec.GeminiService = provider.GeminiStudio
	case googleconfig.VertexOwn(spec.BaseURL):
		spec.Mode = provider.ModeGeminiNative
		spec.GeminiService = provider.GeminiVertex
		spec.MessagesPlatform = provider.PlatformVertex
	case googleconfig.VertexHosted(spec.BaseURL):
		spec.GeminiService = provider.GeminiVertex
		spec.MessagesPlatform = provider.PlatformVertex
		spec.ModelsDevID = "google-vertex"
	}
	return spec
}

// routeHook adapts Google routes to the active account type: AI Studio, Code Assist, Antigravity, or Vertex AI.
func routeHook(route provider.Route, settings config.View) provider.Route {
	wantNative := settings.Config() != nil && settings.GetString(providerconfig.APIMode) == string(provider.ModeGeminiNative)
	switch route.Auth {
	case provider.AuthOAuth:
		route.Mode = provider.ModeGeminiNative
		if route.Resolved != nil {
			resolved := *route.Resolved
			resolved.Mode = provider.ModeGeminiNative
			resolved.Auth = provider.AuthOAuth
			resolved.BaseURL = route.BaseURL
			resolved.ModelsURL = ""
			resolved.GeminiService = ""
			resolved.MessagesPlatform = ""
			resolved.EchoesReasoning = true
			resolved.Included = true
			resolved.ModelLimits = true
			if googlecredentials.IsAntigravityRoute(settings, route) {
				resolved.Assist = antigravityAssist
				// Antigravity answers a request whose system prompt names another agent with a quota error, whatever quota the
				// account has left. So icebath's identity is the one part not sent unless the provider's System prompt setting names
				// it, and the request opens with Antigravity's own identity section instead.
				resolved.PromptRefused = []string{promptconfig.Identity}
			} else {
				resolved.Assist = codeAssistConfig
				resolved.PromptRefused = nil
			}
			route.Resolved = &resolved
		}
	case provider.AuthGCPOAuth:
		if googleconfig.Native(route.BaseURL) {
			route.Mode = provider.ModeGeminiNative
		} else if route.Mode == provider.ModeGeminiNative && !wantNative {
			route.Mode = provider.ModeChatCompletions
		}
		if route.Resolved != nil {
			resolved := *route.Resolved
			resolved.Auth = provider.AuthGCPOAuth
			resolved.BaseURL = route.BaseURL
			resolved.ModelsURL = ""
			resolved.ModelsDevID = "google-vertex"
			resolved.GeminiService = provider.GeminiVertex
			resolved.MessagesPlatform = provider.PlatformVertex
			resolved.Assist = nil
			resolved.PromptRefused = nil
			resolved.EchoesReasoning = false
			resolved.Included = false
			resolved.ModelLimits = false
			route.Resolved = &resolved
		}
	default:
		if googleconfig.Native(route.BaseURL) {
			route.Mode = provider.ModeGeminiNative
		} else if route.Mode == provider.ModeGeminiNative && !wantNative {
			route.Mode = provider.ModeChatCompletions
		}
		if route.Resolved != nil {
			resolved := *route.Resolved
			resolved.Auth = provider.AuthAPIKey
			resolved.BaseURL = route.BaseURL
			resolved.ModelsURL = provider.ModelsURL(route.BaseURL)
			resolved.ModelsDevID = "google"
			resolved.Assist = nil
			resolved.PromptRefused = nil
			resolved.MessagesPlatform = ""
			resolved.EchoesReasoning = false
			resolved.Included = false
			resolved.ModelLimits = false
			switch {
			case googleconfig.Studio(route.BaseURL):
				resolved.GeminiService = provider.GeminiStudio
			case googleconfig.VertexOwn(route.BaseURL):
				resolved.GeminiService = provider.GeminiVertex
				resolved.MessagesPlatform = provider.PlatformVertex
			case googleconfig.VertexHosted(route.BaseURL):
				resolved.GeminiService = provider.GeminiVertex
				resolved.MessagesPlatform = provider.PlatformVertex
			default:
				resolved.GeminiService = ""
			}
			route.Resolved = &resolved
		}
	}
	return route
}

// requestHeaders sets Antigravity's dynamic User-Agent header on OAuth routes of Antigravity accounts.
func requestHeaders(call *provider.Call) map[string]string {
	if call.Route.Auth != provider.AuthOAuth || !googlecredentials.IsAntigravityRoute(call.Settings, call.Route) {
		return nil
	}
	agent := cmp.Or(googlecredentials.Setting(call.Settings), googlecredentials.Agent(call.Route.Headers))
	return map[string]string{"User-Agent": googlecredentials.UserAgent(call.Context, call.Settings.Getenv, agent)}
}

// extraBody formats thinking configuration for AI Studio, Code Assist, Antigravity, and Vertex AI routes.
func extraBody(call *provider.Call) map[string]any {
	switch call.Route.Auth {
	case provider.AuthOAuth:
		if thinking := provider.GeminiThinking(call.Facts, call.Ask); thinking != nil {
			return map[string]any{"thinking_config": thinking}
		}
		return nil
	case provider.AuthGCPOAuth:
		if call.Route.Mode == provider.ModeAnthropicMessages {
			return nil
		}
		if call.Route.Mode == provider.ModeGeminiNative {
			raw := provider.GeminiThinking(call.Facts, call.Ask)
			if raw == nil {
				return nil
			}
			out := map[string]any{"thinking_config": raw}
			if call.Facts.MaxOutput > 0 && provider.Rung(call.Ask.Requested()) > provider.Rung("high") {
				out["max_output_tokens"] = call.Facts.MaxOutput
			}
			return out
		}
		if call.Facts.Vendor != "" && call.Facts.Vendor != "google" {
			return nil
		}
		thinking := provider.GeminiSnake(provider.GeminiThinking(call.Facts, call.Ask))
		if thinking == nil {
			return nil
		}
		return map[string]any{"extra_body": map[string]any{"google": map[string]any{"thinking_config": thinking}}}
	default:
		raw := provider.GeminiThinking(call.Facts, call.Ask)
		if raw == nil {
			return nil
		}
		if compatible(call.Route.BaseURL) {
			thinking := provider.GeminiSnake(raw)
			if thinking == nil {
				return nil
			}
			return map[string]any{"extra_body": map[string]any{"google": map[string]any{"thinking_config": thinking}}}
		}
		out := map[string]any{"thinking_config": raw}
		if call.Facts.MaxOutput > 0 && provider.Rung(call.Ask.Requested()) > provider.Rung("high") && googleconfig.Native(call.Route.BaseURL) {
			out["max_output_tokens"] = call.Facts.MaxOutput
		}
		return out
	}
}
