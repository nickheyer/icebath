package provider

import (
	"slices"
	"strings"
)

// Efforts from least to most, as every wire names them
var Ladder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// Efforts a model can be told to think with, least first: what a setting offers and an OpenAI compatible endpoint takes in reasoning_effort
var Efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// What a request asks of the model's reasoning: nothing, thinking off, or an effort
type Ask struct {
	// Whether the request asks anything
	Set bool
	// Thinking turned off
	Off bool
	// Effort asked for in lower case, empty for the model's own
	Effort string
}

// What the request's reasoning asks: none, false and disabled turn thinking off, a level asks for it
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

// Ask for thinking at the effort
func Effort(effort string) *Ask {
	return &Ask{Set: true, Effort: effort}
}

// Explicit effort of the ask, empty when it asks none or turns thinking off
func (a Ask) Requested() string {
	if !a.Set || a.Off {
		return ""
	}
	return a.Effort
}

// Ask as the reasoning object OpenAI compatible routers take: enabled, and the effort when one is asked
func (a Ask) Object() map[string]any {
	object := map[string]any{"enabled": !a.Off}
	if a.Effort != "" {
		object["effort"] = a.Effort
	}
	return object
}

// Place of the effort on the ladder, -1 off it
func Rung(effort string) int {
	return slices.Index(Ladder, effort)
}

// Nearest weaker effort of those supported, the override of a missing one when supported, the request as it is when supported or off the
// ladder. The weakest supported when none is weaker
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

// Ask with its effort clamped onto the supported vocabulary
func (a Ask) Clamped(supported []string) Ask {
	if a.Effort != "" {
		a.Effort = ClampEffort(a.Effort, supported, nil)
	}
	return a
}

// ReasoningFields names where a wire puts a request's reasoning: the field that turns it on or off, the field that carries an effort, and
// the field that carries a budget in tokens, each a path of keys joined by dots. Budget is empty for a wire with no budget. A refusal of
// one of them is kept in Facts.Refused under the same path.
type ReasoningFields struct {
	Switch, Effort, Budget string
}

// Where each wire the host knows puts reasoning: an OpenAI compatible chat request (reasoning_effort), a Responses request and a router's
// reasoning object (reasoning.effort), a chat request that switches thinking apart from its effort (thinking and reasoning_effort), an
// Anthropic Messages request (thinking, output_config.effort and thinking.budget_tokens) and a Gemini request (thinkingConfig, its
// thinkingLevel and thinkingBudget).
var (
	ChatFields      = ReasoningFields{Switch: FieldReasoningEffort, Effort: FieldReasoningEffort}
	ResponsesFields = ReasoningFields{Switch: FieldReasoning, Effort: FieldReasoningObjectEffort}
	ToggleFields    = ReasoningFields{Switch: FieldThinking, Effort: FieldReasoningEffort}
	AnthropicFields = ReasoningFields{Switch: FieldThinking, Effort: FieldOutputEffort, Budget: FieldThinkingBudget}
	GeminiFields    = ReasoningFields{Switch: FieldThinkingConfig, Effort: FieldThinkingLevel, Budget: FieldThinkingTokens}
)

// ReasoningFieldsOf returns where a request over the API puts reasoning: the chat fields for chat completions, the Responses fields for
// the Responses API and the Codex app server, the Anthropic fields for Anthropic Messages and for Bedrock Converse, which carries them as
// the model's own fields, and the Gemini fields for Gemini's native API.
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

// Reasoned is what a request sends of reasoning, decided from what is known of the model and what the request asks.
type Reasoned struct {
	// Send is false when the request sends no reasoning field, which leaves reasoning to the provider.
	Send bool
	// Off turns reasoning off.
	Off bool
	// Effort is the effort to send, moved onto the efforts the model takes when they are known. It is empty for a budget, and for reasoning
	// turned on at the provider's own effort.
	Effort string
	// Budget is the reasoning budget in tokens to send in place of an effort, 0 for none.
	Budget int
}

// Reasoned returns what a request for the model sends of reasoning on a wire that puts it in the fields given:
//   - nothing when the request asks nothing, when a source says the model takes no reasoning, or once the provider refused the wire's
//     reasoning field;
//   - reasoning off when asked, unless the model can't turn it off, which then sends nothing;
//   - a budget in tokens for a model that takes a budget and no named effort, or once the provider refused the effort field;
//   - otherwise the effort asked, the provider's default when it asks none, moved onto the efforts the model takes when a source or a
//     refusal names them. An effort no source checks is sent as asked, and a refusal of it teaches the rest.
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

// TurnsOff reports whether a request may turn the model's reasoning off on a wire that puts it in the fields given: not when a source says
// the model always reasons, not once the provider refused the off form, and not when the efforts a source names lack none and nothing says
// the model has a switch or a budget to turn it off with.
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

// EffortsFor returns the efforts the model takes in the field: those the provider's refusal of the field named, otherwise those a source
// states. nil when none is known.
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

// Thinking budget in tokens that each effort asks of a model that takes a budget
var budgets = map[string]int{"minimal": 1024, "low": 4000, "medium": 8000, "high": 16000, "xhigh": 32000, "max": 32000, "ultra": 32000}

// Budget returns the reasoning budget in tokens that the effort asks of a model that takes a budget, the medium one for an effort off the
// ladder.
func Budget(effort string) int {
	if budget, ok := budgets[strings.ToLower(strings.TrimSpace(effort))]; ok {
		return budget
	}
	return budgets["medium"]
}

// ChatReasoning returns the reasoning_effort field of an OpenAI compatible chat request for the ask: none to turn reasoning off, otherwise
// the effort. nil when the request sends none.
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

// ResponsesReasoning returns the reasoning object of a Responses request for the ask: effort none to turn reasoning off, otherwise the
// effort, or no effort for the provider's own. nil when the request sends none. The wire adds the fields of its own, such as the summary.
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

// NestedReasoning returns the reasoning object an OpenAI compatible router takes for the ask: enabled false to turn reasoning off,
// otherwise enabled with the effort. nil when the request sends none.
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

// ThinkingToggle returns the fields of a chat request that switches thinking apart from its effort: thinking disabled to turn it off, the
// effort at the top of the body with thinking enabled in the body too when always is set, otherwise thinking enabled. Both are nil when the
// request sends no reasoning.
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

// Efforts as an Anthropic adaptive request's output_config.effort names them, for the ladder's names it lacks
var anthropicEfforts = map[string]string{"minimal": "low", "ultra": "max"}

// AnthropicThinking returns the fields of an Anthropic Messages request that ask for the reasoning the ask wants: thinking disabled to turn
// it off, a thinking budget with the temperature and output room a budget needs for a model that takes a budget, otherwise adaptive
// thinking at the effort. Empty when the request sends none. maxTokens is the output cap the request asks.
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
			if named, ok := anthropicEfforts[effort]; ok && len(facts.EffortsFor(FieldOutputEffort)) == 0 {
				effort = named
			}
			out["output_config"] = map[string]any{"effort": effort}
		}
	}
	return facts.ApplyRefused(out)
}

// GeminiThinking returns the thinkingConfig of a Gemini request for the ask, in the camel case of the native API: thoughts left out with a
// budget of 0, or the level none where the model names one, to turn thinking off; a budget for a model that takes a budget and no named
// level; otherwise the level asked. nil when the request sends none.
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

// Gemini thinking config in the snake case the OpenAI compatible surfaces take, nil when it says nothing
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

// emptied returns nil for a body with no field left, the body otherwise.
func emptied(body map[string]any) map[string]any {
	if len(body) == 0 {
		return nil
	}
	return body
}
