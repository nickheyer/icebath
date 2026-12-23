package models

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	githubcopilotconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	copilotcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

const timeout = 8 * time.Second

// Extra metadata keys stored on listed Copilot model rows.
const (
	// ExtraFamily and ExtraVersion store the Copilot model family and served version.
	ExtraFamily  = "family"
	ExtraVersion = "version"
	// ExtraPreview is true when Copilot marks the model as a preview.
	ExtraPreview = "preview"
	// ExtraPremium marks models that consume premium requests, and ExtraMultiplier is the request multiplier.
	ExtraPremium    = "premium"
	ExtraMultiplier = "premium_multiplier"
	// ExtraFallback is true when Copilot uses the model as its fallback.
	ExtraFallback = "chat_fallback"
	// ExtraCategory is the model picker's category for the model.
	ExtraCategory = "picker_category"
	// ExtraPolicy is the account policy state (e.g. enabled), and ExtraTerms is the acceptance prompt text.
	ExtraPolicy = "policy_state"
	ExtraTerms  = "policy_terms"
	// ExtraTokenizer is the tokenizer name reported by Copilot (for example, a tiktoken encoding).
	ExtraTokenizer = "tokenizer"
	// ExtraEndpoints is the list of API paths Copilot serves the model on.
	ExtraEndpoints = "endpoints"
	// ExtraStreaming and ExtraParallelTools are the model's stated streaming and parallel tool call support.
	ExtraStreaming     = "streaming"
	ExtraParallelTools = "parallel_tool_calls"
	// ExtraImages, ExtraImageSize, and ExtraMediaTypes store per-prompt image count, byte size, and media type limits.
	ExtraImages     = "max_prompt_images"
	ExtraImageSize  = "max_prompt_image_size"
	ExtraMediaTypes = "image_media_types"
	// ExtraNonStreamingOutput is the output cap for a request that does not stream.
	ExtraNonStreamingOutput = "max_non_streaming_output"
	// ExtraThinkingBudget and ExtraThinkingFloor are the upper and lower limits of the model's reasoning budget.
	ExtraThinkingBudget = "max_thinking_budget"
	ExtraThinkingFloor  = "min_thinking_budget"
)

// listing fetches models available to the Copilot account.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

func (listing) Kinds() []string {
	return []string{githubcopilotconfig.CopilotName}
}

// List fetches the Copilot account's model catalog from its /models endpoint. CLI routes list their own models.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Mode == provider.ModeACP {
		return nil, false
	}
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		base = githubcopilotconfig.CopilotBaseURL
	}
	headers := copilotcredentials.Headers()
	headers["Accept"] = "application/json"
	maps.Copy(headers, route.ModelsKeyForm().Headers(route.APIKey))
	maps.Copy(headers, route.Headers)
	data, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, base+"/models", timeout, headers)
	if err != nil {
		log.Debug().Err(err).Str("url", route.Address.Put(base)+"/models").Msg("Failed to fetch Copilot model list")
		return nil, false
	}
	rows, ok := Rows(data)
	if !ok {
		log.Debug().Str("url", route.Address.Put(base)+"/models").Msg("Copilot model list response missing data array")
	}
	return rows, ok
}

// Rows parses Copilot /models items into Facts, preserving order. Models with model_picker_enabled=false are hidden unless no chat model is enabled in the picker. Returns false if data is not a list.
func Rows(data any) ([]provider.Facts, bool) {
	items, ok := data.([]any)
	if reply, isObject := data.(map[string]any); isObject {
		items, ok = reply["data"].([]any)
	}
	if !ok {
		return nil, false
	}
	var rows []provider.Facts
	seen := map[string]bool{}
	picked := false
	for _, raw := range items {
		item, isObject := raw.(map[string]any)
		if !isObject {
			continue
		}
		facts, read := Row(item)
		if !read || seen[facts.ID] {
			continue
		}
		seen[facts.ID] = true
		picked = picked || facts.Chat() && !facts.Hidden
		rows = append(rows, facts)
	}
	if !picked {
		for i := range rows {
			rows[i].Hidden = false
		}
	}
	return rows, true
}

// Row parses a single Copilot model item into Facts, returning false if id is missing.
func Row(item map[string]any) (provider.Facts, bool) {
	id := strings.TrimSpace(text(item["id"]))
	if id == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: id, Title: text(item["name"]), Vendor: text(item["vendor"])}
	extra := map[string]any{}
	if version := text(item["version"]); version != "" {
		extra[ExtraVersion] = version
	}
	if preview, stated := item["preview"].(bool); stated {
		extra[ExtraPreview] = preview
	}
	if enabled, stated := item["model_picker_enabled"].(bool); stated && !enabled {
		facts.Hidden = true
	}
	if category := text(item["model_picker_category"]); category != "" {
		extra[ExtraCategory] = category
	}
	facts.Default = item["is_chat_default"] == true
	if fallback, stated := item["is_chat_fallback"].(bool); stated {
		extra[ExtraFallback] = fallback
	}
	if billing, stated := item["billing"].(map[string]any); stated {
		if premium, ok := billing["is_premium"].(bool); ok {
			extra[ExtraPremium] = premium
		}
		if multiplier, ok := billing["multiplier"].(float64); ok {
			extra[ExtraMultiplier] = multiplier
		}
	}
	if policy, stated := item["policy"].(map[string]any); stated {
		if state := text(policy["state"]); state != "" {
			extra[ExtraPolicy] = state
		}
		if terms := text(policy["terms"]); terms != "" {
			extra[ExtraTerms] = terms
		}
	}
	endpoints := words(item["supported_endpoints"])
	if len(endpoints) > 0 {
		extra[ExtraEndpoints] = endpoints
		for _, endpoint := range endpoints {
			if api := provider.APIOfEndpoint(endpoint); api != "" && !slices.Contains(facts.APIs, api) {
				facts.APIs = append(facts.APIs, api)
			}
		}
	}
	switch capabilities := item["capabilities"].(type) {
	case map[string]any:
		capable(&facts, capabilities, extra)
	case []any:
		// Legacy array form lists capability names directly.
		named := words(capabilities)
		facts.Reasoning.Known = true
		facts.Reasoning.Takes = slices.ContainsFunc(named, func(word string) bool { return strings.EqualFold(word, "reasoning") })
	}
	if facts.Kind == "chat" && len(endpoints) > 0 && len(facts.APIs) == 0 {
		// Copilot does not serve the model on any chat API, such as a code completion model.
		facts.Kind = "completion"
	}
	if len(extra) > 0 {
		facts.Extra = extra
	}
	return facts, true
}

// capable reads a Copilot capabilities object: the model's type, limits, abilities and reasoning.
func capable(facts *provider.Facts, capabilities map[string]any, extra map[string]any) {
	switch kind := strings.ToLower(text(capabilities["type"])); kind {
	case "chat":
		facts.Kind = "chat"
	case "embeddings", "embedding":
		facts.Kind = "embedding"
	case "":
	default:
		// Preserve non-chat types verbatim (e.g. completion) so they are not offered as chat models.
		facts.Kind = kind
	}
	if family := text(capabilities["family"]); family != "" {
		extra[ExtraFamily] = family
	}
	if tokenizer := text(capabilities["tokenizer"]); tokenizer != "" {
		extra[ExtraTokenizer] = tokenizer
	}
	limits, _ := capabilities["limits"].(map[string]any)
	window, prompt := whole(limits["max_context_window_tokens"]), whole(limits["max_prompt_tokens"])
	facts.Window, facts.MaxInput, facts.MaxOutput = max(window, prompt), prompt, whole(limits["max_output_tokens"])
	if window > 0 && prompt > 0 && prompt < window {
		facts.Usable = float64(prompt) / float64(window)
	}
	if output := whole(limits["max_non_streaming_output_tokens"]); output > 0 {
		extra[ExtraNonStreamingOutput] = output
	}
	if vision, ok := limits["vision"].(map[string]any); ok {
		if images := whole(vision["max_prompt_images"]); images > 0 {
			extra[ExtraImages] = images
		}
		if size := whole(vision["max_prompt_image_size"]); size > 0 {
			extra[ExtraImageSize] = size
		}
		if types := words(vision["supported_media_types"]); len(types) > 0 {
			extra[ExtraMediaTypes] = types
		}
	}
	supports, stated := capabilities["supports"].(map[string]any)
	if !stated {
		return
	}
	if vision, ok := supports["vision"].(bool); ok {
		facts.Inputs = []string{"text"}
		if vision {
			facts.Inputs = append(facts.Inputs, "image")
		}
	}
	if tools, ok := supports["tool_calls"].(bool); ok {
		facts.Tools = provider.TriOf(tools)
	}
	if structured, ok := supports["structured_outputs"].(bool); ok {
		facts.Structured = provider.TriOf(structured)
	}
	if streaming, ok := supports["streaming"].(bool); ok {
		extra[ExtraStreaming] = streaming
	}
	if parallel, ok := supports["parallel_tool_calls"].(bool); ok {
		extra[ExtraParallelTools] = parallel
	}
	// Structured capabilities explicitly declare reasoning support; absence indicates no reasoning.
	reasoning := &facts.Reasoning
	reasoning.Known = true
	for _, effort := range words(supports["reasoning_effort"]) {
		if level := strings.ToLower(effort); !slices.Contains(reasoning.Efforts, level) {
			reasoning.Efforts = append(reasoning.Efforts, level)
		}
	}
	adaptive, _ := supports["adaptive_thinking"].(bool)
	most, least := whole(supports["max_thinking_budget"]), whole(supports["min_thinking_budget"])
	if most > 0 {
		extra[ExtraThinkingBudget] = most
	}
	if least > 0 {
		extra[ExtraThinkingFloor] = least
	}
	reasoning.Budget = most > 0
	reasoning.Takes = len(reasoning.Efforts) > 0 || adaptive || reasoning.Budget
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// words returns trimmed non-empty strings from a decoded JSON slice.
func words(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		if word := text(item); word != "" {
			out = append(out, word)
		}
	}
	return out
}

// whole converts a positive JSON number to int, or returns 0.
func whole(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
