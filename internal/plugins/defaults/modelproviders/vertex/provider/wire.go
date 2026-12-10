package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// extraBody attaches snake_case thinking_config under extra_body.google for Google-published or unknown-vendor models.
func extraBody(call *provider.Call) map[string]any {
	if call.Route.Mode == provider.ModeAnthropicMessages || call.Facts.Vendor != "" && call.Facts.Vendor != "google" {
		return nil
	}
	thinking := provider.GeminiSnake(provider.GeminiThinking(call.Facts, call.Ask))
	if thinking == nil {
		return nil
	}
	return map[string]any{"extra_body": map[string]any{"google": map[string]any{"thinking_config": thinking}}}
}
