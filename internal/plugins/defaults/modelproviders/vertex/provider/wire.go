package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// extraBody returns the request's thinking config in the snake case google block that Vertex's OpenAI compatible surface takes, for a
// model the listing states Google publishes, or one no listing states a publisher for. Nothing is sent when the request sends no reasoning.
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
