package provider

import (
	"slices"
	"strings"
	"sync"
)

// Ladder lists all reasoning effort levels from weakest to strongest.
var Ladder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// Efforts lists standard reasoning effort levels offered in settings and OpenAI-compatible reasoning_effort fields.
var Efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// Ask represents a parsed reasoning request: unset, disabled, or a specific effort level.
type Ask struct {
	// Set reports whether reasoning was explicitly configured.
	Set bool
	// Off reports whether reasoning is explicitly disabled.
	Off bool
	// Effort is the lowercased requested effort level, or empty to use the model default.
	Effort string
}

// Ask parses r into an Ask ("none", "false", "disabled", and "off" disable reasoning).
func (r ReasoningRequest) Ask() Ask {
	effort := strings.ToLower(strings.TrimSpace(r.Effort))
	switch effort {
	case "":
		return Ask{}
	case "none", "false", "disabled", "off":
		return Ask{Set: true, Off: true}
	}
	return Ask{Set: true, Effort: effort}
}

// Effort constructs an Ask enabling reasoning at effort.
func Effort(effort string) *Ask {
	return &Ask{Set: true, Effort: effort}
}

// Requested returns the active effort level, or empty if unset or disabled.
func (a Ask) Requested() string {
	if !a.Set || a.Off {
		return ""
	}
	return a.Effort
}

// Object formats a as an OpenAI-compatible router reasoning object.
func (a Ask) Object() map[string]any {
	object := map[string]any{"enabled": !a.Off}
	if a.Effort != "" {
		object["effort"] = a.Effort
	}
	return object
}

// Rung returns the zero-based index of effort in Ladder, or -1 if absent.
func Rung(effort string) int {
	return slices.Index(Ladder, effort)
}

// ClampEffort maps effort to the nearest weaker supported level (or override, or weakest supported if none is weaker).
// Efforts already supported or outside Ladder are returned unchanged.
func ClampEffort(effort string, supported []string, overrides map[string]string) string {
	requested := strings.ToLower(strings.TrimSpace(effort))
	if requested == "" || len(supported) == 0 {
		return effort
	}
	var levels []string
	for _, s := range supported {
		if level := strings.ToLower(strings.TrimSpace(s)); Rung(level) >= 0 {
			levels = append(levels, level)
		}
	}
	if len(levels) == 0 || slices.Contains(levels, requested) {
		return effort
	}
	if override, ok := overrides[requested]; ok && slices.Contains(levels, override) {
		return override
	}
	at := Rung(requested)
	if at < 0 {
		return effort
	}
	best, bestAt, least, leastAt := "", -1, "", len(Ladder)
	for _, level := range levels {
		if level == "none" {
			continue
		}
		i := Rung(level)
		if i < at && i > bestAt {
			best, bestAt = level, i
		}
		if i < leastAt {
			least, leastAt = level, i
		}
	}
	switch {
	case best != "":
		return best
	case least != "":
		return least
	}
	return effort
}

// Clamped returns a copy of a with Effort clamped to supported.
func (a Ask) Clamped(supported []string) Ask {
	if a.Effort != "" {
		a.Effort = ClampEffort(a.Effort, supported, nil)
	}
	return a
}

// ReasoningFields specifies dotted JSON paths for reasoning fields on a wire format.
type ReasoningFields struct {
	Switch, Effort, Budget string
}

// Wire-specific reasoning field paths for OpenAI chat, Responses, toggled chat, Anthropic Messages, and Gemini.
var (
	ChatFields      = ReasoningFields{Switch: FieldReasoningEffort, Effort: FieldReasoningEffort}
	ResponsesFields = ReasoningFields{Switch: FieldReasoning, Effort: FieldReasoningObjectEffort}
	ToggleFields    = ReasoningFields{Switch: FieldThinking, Effort: FieldReasoningEffort}
	AnthropicFields = ReasoningFields{Switch: FieldThinking, Effort: FieldOutputEffort, Budget: FieldThinkingBudget}
	GeminiFields    = ReasoningFields{Switch: FieldThinkingConfig, Effort: FieldThinkingLevel, Budget: FieldThinkingTokens}
)

// ReasoningFieldsOf returns the ReasoningFields for mode.
func ReasoningFieldsOf(mode APIMode) ReasoningFields {
	switch mode {
	case ModeCodexResponses, ModeCodexAppServer:
		return ResponsesFields
	case ModeAnthropicMessages, ModeBedrockConverse:
		return AnthropicFields
	case ModeGeminiNative:
		return GeminiFields
	}
	return ChatFields
}

// Reasoned holds the resolved reasoning parameters for a request given model facts and refusals.
type Reasoned struct {
	// Send reports whether any reasoning field should be included in the request.
	Send bool
	// Off disables reasoning.
	Off bool
	// Effort is the clamped effort string, or empty when using a token budget or provider default.
	Effort string
	// Budget is the token budget to send instead of a named effort, or 0 if unused.
	Budget int
}

// Reasoned resolves what reasoning parameters to send for ask given f and wire fields.
func (f Facts) Reasoned(ask Ask, fields ReasoningFields) Reasoned {
	reasoning := f.Reasoning
	switch {
	case !ask.Set, !f.Sends(fields.Switch), reasoning.Known && !reasoning.Takes:
		return Reasoned{}
	case ask.Off || ask.Effort == "none":
		if !f.TurnsOff(fields) {
			return Reasoned{}
		}
		return Reasoned{Send: true, Off: true}
	}
	efforts := f.EffortsFor(fields.Effort)
	effort := firstText(ask.Effort, reasoning.Default, "medium")
	if fields.Budget != "" && f.Sends(fields.Budget) && (reasoning.Budget && len(efforts) == 0 || !f.Sends(fields.Effort)) {
		return Reasoned{Send: true, Budget: Budget(effort)}
	}
	if !f.Sends(fields.Effort) {
		return Reasoned{Send: true}
	}
	if len(efforts) > 0 {
		effort = ClampEffort(effort, efforts, nil)
	}
	return Reasoned{Send: true, Effort: effort}
}

// TurnsOff reports whether reasoning can be disabled on fields without violating mandatory reasoning constraints or refusals.
func (f Facts) TurnsOff(fields ReasoningFields) bool {
	if f.Reasoning.Mandatory {
		return false
	}
	for _, field := range []string{fields.Switch, fields.Effort} {
		if remedy, ok := f.Remedy(field); ok && remedy.Kind == RemedyOn {
			return false
		}
	}
	efforts := f.EffortsFor(fields.Effort)
	switch {
	case len(efforts) == 0, slices.Contains(efforts, "none"), f.Reasoning.Toggle:
		return true
	}
	return fields.Budget != "" && f.Reasoning.Budget && f.Sends(fields.Budget)
}

// EffortsFor returns supported effort names for field from learned refusals or model facts, or nil if unknown.
func (f Facts) EffortsFor(field string) []string {
	if remedy, ok := f.Remedy(field); ok && remedy.Kind == RemedyOneOf {
		efforts := make([]string, 0, len(remedy.Values))
		for _, value := range remedy.Values {
			efforts = append(efforts, strings.ToLower(value))
		}
		return efforts
	}
	return slices.Clone(f.Reasoning.Efforts)
}

// budgets maps effort levels to thinking token budgets.
var budgets = sync.OnceValue(func() map[string]int {
	return map[string]int{"minimal": 1024, "low": 4000, "medium": 8000, "high": 16000, "xhigh": 32000, "max": 32000, "ultra": 32000}
})

// Budget returns the thinking token budget for effort, defaulting to medium.
func Budget(effort string) int {
	if budget, ok := budgets()[strings.ToLower(strings.TrimSpace(effort))]; ok {
		return budget
	}
	return budgets()["medium"]
}

// ChatReasoning builds the reasoning_effort payload for OpenAI-compatible chat completions, or nil if omitted.
func ChatReasoning(facts Facts, ask Ask) map[string]any {
	reasoned := facts.Reasoned(ask, ChatFields)
	var out map[string]any
	switch {
	case !reasoned.Send:
		return nil
	case reasoned.Off:
		out = map[string]any{FieldReasoningEffort: "none"}
	case reasoned.Effort != "":
		out = map[string]any{FieldReasoningEffort: reasoned.Effort}
	default:
		return nil
	}
	return emptied(facts.ApplyRefused(out))
}

// ResponsesReasoning builds the reasoning object for Responses API requests, or nil if omitted.
func ResponsesReasoning(facts Facts, ask Ask) map[string]any {
	reasoned := facts.Reasoned(ask, ResponsesFields)
	object := map[string]any{}
	switch {
	case !reasoned.Send:
		return nil
	case reasoned.Off:
		object["effort"] = "none"
	case reasoned.Effort != "":
		object["effort"] = reasoned.Effort
	}
	body := facts.ApplyRefused(map[string]any{FieldReasoning: object})
	reasoning, ok := body[FieldReasoning].(map[string]any)
	if !ok {
		return nil
	}
	return reasoning
}

// NestedReasoning builds the nested reasoning object for OpenAI-compatible routers, or nil if omitted.
func NestedReasoning(facts Facts, ask Ask) map[string]any {
	reasoned := facts.Reasoned(ask, ResponsesFields)
	object := map[string]any{"enabled": !reasoned.Off}
	switch {
	case !reasoned.Send:
		return nil
	case !reasoned.Off && reasoned.Effort != "":
		object["effort"] = reasoned.Effort
	}
	return emptied(facts.ApplyRefused(map[string]any{FieldReasoning: object}))
}

// ThinkingToggle builds extra and top-level reasoning fields for chat endpoints that separate thinking toggles from reasoning_effort.
func ThinkingToggle(facts Facts, ask Ask, always bool) (extra, top map[string]any) {
	reasoned := facts.Reasoned(ask, ToggleFields)
	switch {
	case !reasoned.Send:
		return nil, nil
	case reasoned.Off:
		return emptied(facts.ApplyRefused(map[string]any{FieldThinking: map[string]any{"type": "disabled"}})), nil
	case reasoned.Effort != "":
		extra = map[string]any{}
		if always {
			extra[FieldThinking] = map[string]any{"type": "enabled"}
		}
		return emptied(facts.ApplyRefused(extra)), emptied(facts.ApplyRefused(map[string]any{FieldReasoningEffort: reasoned.Effort}))
	}
	return emptied(facts.ApplyRefused(map[string]any{FieldThinking: map[string]any{"type": "enabled"}})), nil
}

// anthropicEffort maps a Ladder level missing from Anthropic adaptive thinking to its supported equivalent and reports whether it did.
func anthropicEffort(effort string) (string, bool) {
	switch effort {
	case "minimal":
		return "low", true
	case "ultra":
		return "max", true
	}
	return "", false
}

// AnthropicThinking builds Anthropic Messages thinking and output_config fields for ask and maxTokens.
func AnthropicThinking(facts Facts, ask Ask, maxTokens int) map[string]any {
	reasoned := facts.Reasoned(ask, AnthropicFields)
	out := map[string]any{}
	switch {
	case !reasoned.Send:
		return out
	case reasoned.Off:
		out[FieldThinking] = map[string]any{"type": "disabled"}
	case reasoned.Budget > 0:
		out[FieldThinking] = map[string]any{"type": "enabled", "budget_tokens": reasoned.Budget}
		out[FieldTemperature] = 1
		out["max_tokens"] = max(maxTokens, reasoned.Budget+4096)
	default:
		out[FieldThinking] = map[string]any{"type": "adaptive", "display": "summarized"}
		if effort := reasoned.Effort; effort != "" {
			if named, ok := anthropicEffort(effort); ok && len(facts.EffortsFor(FieldOutputEffort)) == 0 {
				effort = named
			}
			out["output_config"] = map[string]any{"effort": effort}
		}
	}
	return facts.ApplyRefused(out)
}

// GeminiThinking builds the camelCase thinkingConfig object for native Gemini requests, or nil if omitted.
func GeminiThinking(facts Facts, ask Ask) map[string]any {
	reasoned := facts.Reasoned(ask, GeminiFields)
	config := map[string]any{"includeThoughts": !reasoned.Off}
	switch {
	case !reasoned.Send:
		return nil
	case reasoned.Off && slices.Contains(facts.EffortsFor(FieldThinkingLevel), "none"):
		config["thinkingLevel"] = "none"
	case reasoned.Off:
		config["thinkingBudget"] = 0
	case reasoned.Budget > 0:
		config["thinkingBudget"] = reasoned.Budget
	case reasoned.Effort != "":
		config["thinkingLevel"] = reasoned.Effort
	}
	body := facts.ApplyRefused(map[string]any{FieldThinkingConfig: config})
	thinking, ok := body[FieldThinkingConfig].(map[string]any)
	if !ok {
		return nil
	}
	return thinking
}

// GeminiSnake converts camelCase Gemini thinkingConfig fields to snake_case for OpenAI-compatible endpoints.
func GeminiSnake(config map[string]any) map[string]any {
	out := map[string]any{}
	if include, ok := config["includeThoughts"].(bool); ok {
		out["include_thoughts"] = include
	}
	if level, ok := config["thinkingLevel"].(string); ok && strings.TrimSpace(level) != "" {
		out["thinking_level"] = strings.ToLower(strings.TrimSpace(level))
	}
	switch budget := config["thinkingBudget"].(type) {
	case int:
		out["thinking_budget"] = budget
	case float64:
		out["thinking_budget"] = int(budget)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// emptied returns nil when body has zero fields remaining, or body otherwise.
func emptied(body map[string]any) map[string]any {
	if len(body) == 0 {
		return nil
	}
	return body
}
