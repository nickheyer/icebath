package models

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	copilotcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

const timeout = 8 * time.Second

// Extra keys a listed row carries, for the kind's own hooks and the API note.
const (
	// ExtraFamily is the model family Copilot names, and ExtraVersion the version it serves.
	ExtraFamily  = "family"
	ExtraVersion = "version"
	// ExtraPreview is true when Copilot marks the model as a preview.
	ExtraPreview = "preview"
	// ExtraPremium is true when the model spends the plan's premium requests, and ExtraMultiplier is the count of premium requests
	// that one request spends.
	ExtraPremium    = "premium"
	ExtraMultiplier = "premium_multiplier"
	// ExtraFallback is true when Copilot uses the model as its fallback.
	ExtraFallback = "chat_fallback"
	// ExtraCategory is the model picker's category for the model.
	ExtraCategory = "picker_category"
	// ExtraPolicy is the account's policy state for the model, such as enabled, and ExtraTerms the terms it asks the account to accept.
	ExtraPolicy = "policy_state"
	ExtraTerms  = "policy_terms"
	// ExtraTokenizer is the tokenizer Copilot names for the model, such as a tiktoken encoding.
	ExtraTokenizer = "tokenizer"
	// ExtraEndpoints is the list of API paths Copilot serves the model on.
	ExtraEndpoints = "endpoints"
	// ExtraStreaming and ExtraParallelTools are the model's stated streaming and parallel tool call support.
	ExtraStreaming     = "streaming"
	ExtraParallelTools = "parallel_tool_calls"
	// ExtraImages is the image limit for one prompt, ExtraImageSize the image size limit in bytes, ExtraMediaTypes the image types.
	ExtraImages     = "max_prompt_images"
	ExtraImageSize  = "max_prompt_image_size"
	ExtraMediaTypes = "image_media_types"
	// ExtraNonStreamingOutput is the output cap for a request that does not stream.
	ExtraNonStreamingOutput = "max_non_streaming_output"
	// ExtraThinkingBudget and ExtraThinkingFloor are the upper and lower limits of the model's reasoning budget.
	ExtraThinkingBudget = "max_thinking_budget"
	ExtraThinkingFloor  = "min_thinking_budget"
)

// listing reads the models Copilot lists for the account.
type listing struct{}

func Register(registry *models.Registry) {
	registry.Register(listing{})
}

// List returns every model Copilot lists for the route's account, read from its models path, with every fact each row states. The
// Copilot CLI lists its own models, so a CLI route is not listed here.
func (listing) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != githubcopilotconfig.CopilotName {
		return nil, false
	}
	base := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if base == "" {
		base = githubcopilotconfig.CopilotBaseURL
	}
	headers := copilotcredentials.Headers()
	headers["Accept"] = "application/json"
	if key := strings.TrimSpace(route.APIKey); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	maps.Copy(headers, route.Headers)
	data, err := models.GetJSON(models.Routed(ctx, env.Config, route), env.Config, base+"/models", timeout, headers)
	if err != nil {
		log.Debug().Err(err).Str("url", route.Address.Put(base)+"/models").Msg("Copilot's model list could not be read")
		return nil, false
	}
	rows, ok := Rows(data)
	if !ok {
		log.Debug().Str("url", route.Address.Put(base)+"/models").Msg("Copilot's model list has no data array")
	}
	return rows, ok
}

// Rows returns the facts for every model in a Copilot models reply, in the reply's order. The picker flag hides a model, unless the reply
// does not enable any chat model in the picker, which means the account's reply does not use the flag. ok is false when the reply is
// not a list.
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

// Row returns the facts that an item in a Copilot models reply states. ok is false when the item has no id.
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
		// The older form lists ability words, and names reasoning for a model that reasons.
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
		// Any other type, such as completion, is kept in Copilot's own word, so the model is not offered for chat.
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
	// The structured form states every reasoning ability the model has, so a model without any stated ability does not reason.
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

// words returns the non-empty texts in a decoded list.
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

// whole returns a positive whole number from a decoded JSON number, 0 otherwise.
func whole(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}
