package models

import (
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
)

// OverrideKind is what an override field holds.
type OverrideKind int

const (
	// OverrideToggle is on, off, or unset for automatic detection.
	OverrideToggle OverrideKind = iota + 1
	// OverrideTokens is a count of tokens, zero for automatic detection.
	OverrideTokens
	// OverrideText is one of the field's choices, empty for automatic detection.
	OverrideText
	// OverrideList is a list of names, empty for none.
	OverrideList
)

// OverrideField describes one field of the limit and ability overrides of a provider or model, with what a client shows for it.
type OverrideField struct {
	// Name is the field's name on the wire, and Key the key of the override entry that stores it.
	Name, Key string
	// Title and About are what a client shows for the field.
	Title, About string
	// Kind is what the field holds.
	Kind OverrideKind
	// Choices are the values a text field takes.
	Choices []string
}

// OverrideFields lists every field the overrides of a provider or model have, in the order a client shows them.
func OverrideFields() []OverrideField {
	return []OverrideField{
		{Name: "context_window", Key: modelsconfig.OverrideContext, Title: "Context size", Kind: OverrideTokens,
			About: "Largest prompt the model takes, in tokens. Zero reads it from the provider."},
		{Name: "tools", Key: modelsconfig.OverrideTools, Title: "Tools", Kind: OverrideToggle,
			About: "Whether the model supports tool calling."},
		{Name: "vision", Key: modelsconfig.OverrideVision, Title: "Images", Kind: OverrideToggle,
			About: "Whether the model accepts image inputs."},
		{Name: "reasoning", Key: modelsconfig.OverrideReasoning, Title: "Reasoning", Kind: OverrideToggle,
			About: "Whether the model accepts a reasoning effort setting."},
		{Name: "prompt_caching", Key: modelsconfig.OverrideCaching, Title: "Prompt caching", Kind: OverrideToggle,
			About: "Whether requests mark prompts for provider caching."},
		{Name: "answer_in_reasoning", Key: modelsconfig.OverrideAnswer, Title: "Answers in reasoning", Kind: OverrideToggle,
			About: "Whether replies returned only in reasoning fields become the final answer."},
		{Name: "developer_instructions", Key: modelsconfig.OverrideDeveloper, Title: "Developer instructions", Kind: OverrideToggle,
			About: "Whether instructions use the developer role instead of system."},
		{Name: "reports_cut_as_stop", Key: modelsconfig.OverrideStopCut, Title: "Cut replies end as stop", Kind: OverrideToggle,
			About: "Whether a reply cut off at the output limit reports that it stopped normally."},
		{Name: "max_tokens_param", Key: modelsconfig.OverrideCapField, Title: "Output limit parameter", Kind: OverrideText,
			About: "Which request parameter caps the length of a reply.", Choices: []string{modelsconfig.CapTokens, modelsconfig.CapCompletion}},
		{Name: "system_role", Key: modelsconfig.OverrideSystemRole, Title: "System message role", Kind: OverrideText,
			About: "Which role the system message is sent with.", Choices: []string{modelsconfig.RoleSystem, modelsconfig.RoleDeveloper}},
		{Name: "prompt_cache_key", Key: modelsconfig.OverrideCacheKey, Title: "Prompt cache key", Kind: OverrideToggle,
			About: "Whether requests send a key that keeps related prompts in the provider's cache."},
		{Name: "stream_usage", Key: modelsconfig.OverrideStreamUsage, Title: "Stream usage", Kind: OverrideToggle,
			About: "Whether streamed requests ask the provider for token usage."},
		{Name: "unsupported_params", Key: modelsconfig.OverrideUnsupported, Title: "Left out parameters", Kind: OverrideList,
			About: "Request parameters the provider refuses, which requests leave out."},
	}
}
