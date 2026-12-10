package provider

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// compatible reports whether the address is AI Studio's OpenAI compatible surface.
func compatible(base string) bool {
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(base), "/"))
	return strings.Contains(normalized, "generativelanguage.googleapis.com") && strings.HasSuffix(normalized, "/openai")
}

// extraBody returns the request's thinking config: the snake case google block on the OpenAI compatible surface, and the native config
// elsewhere. On Google's native API an effort above high also asks for the whole output the listing states for the model, because a
// long decode at that effort takes several hops.
func extraBody(call *provider.Call) map[string]any {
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
	if call.Facts.MaxOutput > 0 && provider.Rung(call.Ask.Requested()) > provider.Rung("high") && provider.NativeGemini(call.Route.BaseURL) {
		out["max_output_tokens"] = call.Facts.MaxOutput
	}
	return out
}

// resolve returns the kind as one provider has it: Google's own API spoken natively, and its OpenAI compatible surface over chat
// completions. Only AI Studio's own address is AI Studio's Gemini API
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if provider.NativeGemini(spec.BaseURL) {
		spec.Mode = provider.ModeGeminiNative
	}
	if base := strings.TrimSpace(spec.BaseURL); base != "" && !httpx.BaseHostMatches(base, httpx.BaseHost(geminiconfig.BaseURL)) {
		spec.GeminiService = ""
	}
	return spec
}
