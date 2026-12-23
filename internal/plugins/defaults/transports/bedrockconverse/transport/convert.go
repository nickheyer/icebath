package transport

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// anthropicCarrier identifies stored turns produced by the Anthropic Messages transport.
const anthropicCarrier = string(provider.ModeAnthropicMessages)

// issuerRecord marks the detail entry recording which provider and model produced a turn.
const issuerRecord = "bedrock.native_assistant"

// emptyText replaces blank text blocks rejected by Converse.
const emptyText = "(empty)"

// carried stores replayed reasoning details and ordered content blocks.
type carried struct {
	Details []any `json:"details,omitempty"`
	Blocks  []any `json:"blocks,omitempty"`
}

// fieldReplayedReasoning is the Facts.Refused key for replayed reasoning blocks.
const fieldReplayedReasoning = "messages.content.reasoningContent"

// fieldToolChoice is the Facts.Refused key for forced tool choices.
const fieldToolChoice = "toolConfig.toolChoice"

// markerField returns the Facts.Refused key for cachePoint markers in a given section.
func markerField(placement string) string {
	switch placement {
	case "tools":
		return "toolConfig.tools.cachePoint"
	case "system":
		return "system.cachePoint"
	}
	return "messages.content.cachePoint"
}

func block(kind string, value any) map[string]any { return map[string]any{kind: value} }

func textBlock(text string) map[string]any { return map[string]any{"text": text} }

// safe returns text when non-blank, or emptyText otherwise.
func safe(text string) string {
	if strings.TrimSpace(text) == "" {
		return emptyText
	}
	return text
}

func toolUse(id, name string, input any) map[string]any {
	return block("toolUse", map[string]any{"toolUseId": id, "name": name, "input": input})
}

func reasoningText(text string, signature string) map[string]any {
	rt := map[string]any{"text": text}
	if signature != "" {
		rt["signature"] = signature
	}
	return block("reasoningContent", map[string]any{"reasoningText": rt})
}

func redacted(data string) map[string]any {
	if data == "" || strings.ContainsAny(data, "\r\n") {
		return nil
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return nil
	}
	return block("reasoningContent", map[string]any{"redactedContent": data})
}

// arguments parses JSON tool arguments while preserving number formatting, repairing recoverable JSON or defaulting to an empty object.
func arguments(raw string) any {
	var value any
	if exact([]byte(raw), &value) {
		return value
	}
	if repaired := transport.RepairArguments(raw, ""); repaired != "{}" && exact([]byte(repaired), &value) {
		return value
	}
	return map[string]any{}
}

// decoded unmarshals a JSON object while preserving number formatting.
func decoded(data []byte) (map[string]any, bool) {
	var object map[string]any
	return object, exact(data, &object) && object != nil
}

// exact decodes a single JSON value into into using UseNumber to preserve large integers.
func exact(data []byte, into any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(into) != nil {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

// tokens converts a numeric usage field to int64, returning 0 if non-numeric.
func tokens(value any) int64 {
	switch n := value.(type) {
	case float64:
		return int64(n)
	case json.Number:
		if whole, err := n.Int64(); err == nil {
			return whole
		}
		f, _ := n.Float64()
		return int64(f)
	}
	return 0
}

// mediaBlocks converts message attachments into Converse image blocks or unsupported-media text notices.
func mediaBlocks(m *sessionsv1.Message) []any {
	var out []any
	for _, media := range m.GetMedia() {
		mime := media.GetMimeType()
		if !strings.HasPrefix(mime, "image/") {
			noun, _, _ := strings.Cut(mime, "/")
			out = append(out, textBlock("["+noun+" omitted: "+mime+" is not a supported "+noun+" format]"))
			continue
		}
		format := mime[strings.LastIndex(mime, "/")+1:]
		if format == "jpg" {
			format = "jpeg"
		}
		out = append(out, block("image", map[string]any{"format": format, "source": map[string]any{"bytes": base64.StdEncoding.EncodeToString(media.GetData())}}))
	}
	return out
}

// userBlocks converts a user message into Converse text and image blocks.
func userBlocks(m *sessionsv1.Message) []any {
	return append([]any{textBlock(safe(m.GetText()))}, mediaBlocks(m)...)
}

// ordered rebuilds an assistant turn in its original block order from Converse or Anthropic carriers, matching current tool calls.
func ordered(m *sessionsv1.Message) []any {
	inputs := map[string]any{}
	for _, call := range m.GetToolCalls() {
		inputs[call.GetId()] = arguments(call.GetArguments())
	}
	named := map[string]bool{}
	// Emit each remaining tool call once.
	use := func(id, name string) map[string]any {
		input, ok := inputs[id]
		if !ok || named[id] {
			return nil
		}
		named[id] = true
		return toolUse(id, name, input)
	}
	var out []any
	for _, item := range transport.Carried[carried](m, carrier).Blocks {
		b, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch {
		case b["text"] != nil:
			if text, ok := b["text"].(string); ok {
				out = append(out, textBlock(text))
			}
		case b["reasoningContent"] != nil:
			reasoning, _ := b["reasoningContent"].(map[string]any)
			if text, ok := reasoning["text"].(string); ok {
				out = append(out, reasoningText(text, transport.Text(reasoning["signature"])))
			}
			if r := redacted(transport.Text(reasoning["redactedContentBase64"])); r != nil {
				out = append(out, r)
			}
		case b["toolUse"] != nil:
			tu, _ := b["toolUse"].(map[string]any)
			if block := use(transport.Text(tu["toolUseId"]), transport.Text(tu["name"])); block != nil {
				out = append(out, block)
			}
		}
	}
	if len(out) == 0 {
		for _, item := range transport.Carried[carried](m, anthropicCarrier).Blocks {
			b, _ := item.(map[string]any)
			switch b["type"] {
			case "thinking":
				out = append(out, reasoningText(transport.Text(b["thinking"]), transport.Text(b["signature"])))
			case "redacted_thinking":
				if r := redacted(transport.Text(b["data"])); r != nil {
					out = append(out, r)
				}
			case "text":
				if text := transport.Text(b["text"]); strings.TrimSpace(text) != "" {
					out = append(out, textBlock(text))
				}
			case "tool_use":
				if block := use(transport.Text(b["id"]), transport.Text(b["name"])); block != nil {
					out = append(out, block)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	for _, call := range m.GetToolCalls() {
		if block := use(call.GetId(), call.GetName()); block != nil {
			out = append(out, block)
		}
	}
	return out
}

// details returns stored reasoning details from either the Converse or Anthropic carrier.
func details(m *sessionsv1.Message) []any {
	if own := transport.Carried[carried](m, carrier).Details; len(own) > 0 {
		return own
	}
	return transport.Carried[carried](m, anthropicCarrier).Details
}

// issued reports whether the given provider and model created message m.
func issued(m *sessionsv1.Message, maker, model string) bool {
	for _, d := range transport.Carried[carried](m, carrier).Details {
		if detail, ok := d.(map[string]any); ok && detail["type"] == issuerRecord {
			return transport.Text(detail["provider"]) == maker && transport.Text(detail["model"]) == model
		}
	}
	issuer := transport.Carried[anthropicCarried](m, anthropicCarrier).Issuer
	return issuer != "" && issuer == maker
}

// anthropicCarried reads the issuer field from an Anthropic Messages carrier.
type anthropicCarried struct {
	Issuer string `json:"issuer,omitempty"`
}

// reasoningBlocks extracts signed, unsigned, and redacted reasoning blocks from stored details.
func reasoningBlocks(m *sessionsv1.Message) []any {
	var out []any
	for _, item := range details(m) {
		d, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch d["type"] {
		case "thinking":
			if thinking := transport.Text(d["thinking"]); strings.TrimSpace(thinking) != "" {
				out = append(out, reasoningText(thinking, transport.Text(d["signature"])))
			}
		case "redacted_thinking":
			data := transport.Text(d["data"])
			data = cmp.Or(data, transport.Text(d["redactedContentBase64"]))
			if r := redacted(data); r != nil {
				out = append(out, r)
			}
		}
	}
	if reasoning := m.GetReasoning(); len(out) == 0 && strings.TrimSpace(reasoning) != "" {
		out = append(out, reasoningText(reasoning, ""))
	}
	return out
}

// assistantBlocks builds Converse content blocks for an assistant turn, omitting reasoning for foreign turns or when refused.
func assistantBlocks(m *sessionsv1.Message, own, reasons bool) []any {
	var blocks []any
	if own {
		blocks = ordered(m)
		if len(blocks) == 0 {
			blocks = reasoningBlocks(m)
		} else {
			return withoutReasoningUnless(blocks, reasons)
		}
	}
	if !reasons {
		blocks = nil
	}
	if text := m.GetText(); strings.TrimSpace(text) != "" {
		blocks = append(blocks, textBlock(text))
	}
	for _, call := range m.GetToolCalls() {
		blocks = append(blocks, toolUse(call.GetId(), call.GetName(), arguments(call.GetArguments())))
	}
	return blocks
}

// withoutReasoningUnless filters out reasoningContent blocks unless reasons is true.
func withoutReasoningUnless(blocks []any, reasons bool) []any {
	if reasons {
		return blocks
	}
	return slices.DeleteFunc(slices.Clone(blocks), func(b any) bool { m, _ := b.(map[string]any); return m["reasoningContent"] != nil })
}

// convert builds alternating Converse turns and system blocks, encoding tool history as text when textual is true.
func convert(messages []*sessionsv1.Message, maker, model string, facts provider.Facts, textual bool) ([]any, []any) {
	reasons := facts.Sends(fieldReplayedReasoning)
	var system, turns []any
	add := func(role string, blocks []any) {
		if n := len(turns); n > 0 {
			if last := turns[n-1].(map[string]any); last["role"] == role {
				last["content"] = append(last["content"].([]any), blocks...)
				return
			}
		}
		turns = append(turns, map[string]any{"role": role, "content": blocks})
	}
	for _, m := range messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			if strings.TrimSpace(m.GetText()) != "" {
				system = append(system, textBlock(m.GetText()))
			}
		case sessionsv1.Role_ROLE_TOOL:
			if textual {
				add("assistant", []any{textBlock(resultText(m))})
				continue
			}
			content := append([]any{textBlock(safe(m.GetText()))}, mediaBlocks(m)...)
			add("user", []any{block("toolResult", map[string]any{"toolUseId": m.GetToolCallId(), "content": content})})
		case sessionsv1.Role_ROLE_ASSISTANT:
			blocks := assistantBlocks(m, issued(m, maker, model), reasons)
			if textual && len(m.GetToolCalls()) > 0 {
				blocks = calledText(blocks, m)
			}
			if len(blocks) == 0 {
				blocks = []any{textBlock(emptyText)}
			}
			add("assistant", blocks)
		case sessionsv1.Role_ROLE_USER:
			add("user", userBlocks(m))
		}
	}
	if len(turns) > 0 && turns[0].(map[string]any)["role"] != "user" {
		turns = append([]any{map[string]any{"role": "user", "content": []any{textBlock(emptyText)}}}, turns...)
	}
	if n := len(turns); n > 0 && turns[n-1].(map[string]any)["role"] != "user" {
		turns = append(turns, map[string]any{"role": "user", "content": []any{textBlock(emptyText)}})
	}
	if turns == nil {
		turns = []any{}
	}
	return system, turns
}

// resultText formats a tool result as assistant text when tools are omitted.
func resultText(m *sessionsv1.Message) string {
	lines := []string{m.GetText()}
	for range m.GetMedia() {
		lines = append(lines, "[non-text content]")
	}
	return "[Tool result " + m.GetToolCallId() + "]: " + strings.Join(lines, "\n")
}

// calledText replaces text and toolUse blocks with a text summary of tool calls, keeping reasoning blocks.
func calledText(blocks []any, m *sessionsv1.Message) []any {
	kept := slices.DeleteFunc(slices.Clone(blocks), func(b any) bool {
		block, _ := b.(map[string]any)
		return block["text"] != nil || block["toolUse"] != nil
	})
	lines := make([]string, 0, len(m.GetToolCalls()))
	for _, call := range m.GetToolCalls() {
		lines = append(lines, "  "+cmp.Or(call.GetName(), "tool")+"("+call.GetArguments()+")")
	}
	text := ""
	if said := m.GetText(); said != "" {
		text = said + "\n"
	}
	return append(kept, textBlock(text+"[Tool calls:\n"+strings.Join(lines, "\n")+"\n]"))
}

// choice represents a normalized Converse tool choice.
type choice struct{ kind, name string }

// choiceOf parses an OpenAI, Anthropic, or Converse tool_choice value.
func choiceOf(value any) choice {
	text := ""
	switch v := value.(type) {
	case nil:
		return choice{}
	case string:
		text = strings.TrimSpace(v)
	case map[string]any:
		switch kind, _ := v["type"].(string); kind {
		case "auto", "required", "none", "any":
			return choiceOf(kind)
		}
		for _, kind := range []string{"auto", "any"} {
			if _, ok := v[kind]; ok {
				return choice{kind: kind}
			}
		}
		function, _ := v["function"].(map[string]any)
		forced, _ := v["tool"].(map[string]any)
		name := cmp.Or(transport.Text(function["name"]), transport.Text(forced["name"]), transport.Text(v["name"]))
		if name == "" {
			return choice{kind: "auto"}
		}
		return choice{kind: "tool", name: name}
	}
	switch text {
	case "", "auto":
		return choice{kind: "auto"}
	case "required", "any":
		return choice{kind: "any"}
	case "none":
		return choice{kind: "none"}
	}
	return choice{kind: "tool", name: text}
}

// converseChoice builds toolConfig.toolChoice, mapping reserved aliases and returning nil for auto/unspecified.
func converseChoice(chosen choice, aliases map[string]string) map[string]any {
	switch chosen.kind {
	case "auto", "any":
		return map[string]any{chosen.kind: map[string]any{}}
	case "tool":
		name := chosen.name
		for alias, original := range aliases {
			if original == name {
				name = alias
				break
			}
		}
		return map[string]any{"tool": map[string]any{"name": name}}
	}
	return nil
}

// toolSpecs converts OpenAI tool definitions into Converse toolSpec entries.
func toolSpecs(tools []map[string]any) []any {
	out := make([]any, 0, len(tools))
	for _, t := range tools {
		function, _ := t["function"].(map[string]any)
		params := function["parameters"]
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, block("toolSpec", map[string]any{"name": transport.Text(function["name"]), "description": transport.Text(function["description"]),
			"inputSchema": map[string]any{"json": params}}))
	}
	return out
}

// cachePoint creates a Converse cachePoint marker, including ttl only for 1h.
func cachePoint(lifetime string) map[string]any {
	point := map[string]any{"type": "default"}
	if lifetime == transportconfig.CacheLong {
		point["ttl"] = lifetime
	}
	return block("cachePoint", point)
}

// placements lists request sections that support cachePoint markers.
var placements = []string{"tools", "system", "messages"}

// markerPath matches the JSON path of a cachePoint marker named in a validation message, compiled on first use.
var markerPath = lazyRegexp(`(?i)#/([A-Za-z0-9_./\[\]-]*)`)

// refusedPlacement identifies which section's cachePoint marker Bedrock rejected.
func refusedPlacement(message string) string {
	lower := strings.ToLower(message)
	if !strings.Contains(lower, "cachepoint") || !strings.Contains(lower, "not permitted") && !strings.Contains(lower, "extraneous") {
		return ""
	}
	path := ""
	if m := markerPath().FindStringSubmatch(message); m != nil {
		path = strings.ToLower(m[1])
	}
	if strings.Contains(path, "toolconfig") || strings.Contains(path, "tools") {
		return "tools"
	}
	for _, p := range []string{"system", "messages"} {
		if strings.Contains(path, p) {
			return p
		}
	}
	return "tools"
}

func shallow(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// redactedRefusal matches a validation refusal of redacted or encrypted reasoning, compiled on first use.
var redactedRefusal = lazyRegexp(`(?is)ValidationException.*(?:redacted|encrypt)`)

// stripRedacted removes replayed redactedContent blocks and any turns they leave empty.
func stripRedacted(body map[string]any) (map[string]any, bool) {
	messages, _ := body["messages"].([]any)
	var out []any
	changed := false
	for _, m := range messages {
		message, _ := m.(map[string]any)
		content, _ := message["content"].([]any)
		kept := slices.DeleteFunc(slices.Clone(content), func(b any) bool {
			block, _ := b.(map[string]any)
			reasoning, _ := block["reasoningContent"].(map[string]any)
			return reasoning["redactedContent"] != nil
		})
		if len(kept) == len(content) {
			out = append(out, m)
			continue
		}
		changed = true
		if len(kept) > 0 {
			next := shallow(message)
			next["content"] = kept
			out = append(out, next)
		}
	}
	if !changed {
		return body, false
	}
	next := shallow(body)
	next["messages"] = out
	return next, true
}

// Converse reasoning configuration keys.
const (
	fieldReasoningConfig = "reasoningConfig"
	fieldReasoningEffort = "reasoningConfig.maxReasoningEffort"
)

// configEfforts lists fallback reasoning effort levels for reasoningConfig.
var configEfforts = []string{"low", "medium", "high"}

// reasoning builds additionalModelRequestFields and inferenceConfig overrides for model reasoning.
func reasoning(facts provider.Facts, ask provider.Ask, maxTokens int) (map[string]any, map[string]any) {
	if facts.Sends(provider.FieldThinking) {
		thinking := provider.AnthropicThinking(facts, ask, maxTokens)
		fields := map[string]any{}
		for _, k := range []string{"thinking", "output_config"} {
			if v, ok := thinking[k]; ok {
				fields[k] = v
			}
		}
		inference := map[string]any{}
		if t, _ := fields["thinking"].(map[string]any); t["type"] == "enabled" {
			fields["anthropic_beta"] = []any{"interleaved-thinking-2025-05-14"}
			inference["temperature"] = thinking["temperature"]
			if maxTokens > 0 {
				inference["maxTokens"] = thinking["max_tokens"]
			}
		}
		return fields, inference
	}
	fields := provider.ReasoningFields{Switch: fieldReasoningConfig, Effort: fieldReasoningEffort}
	reasoned := facts.Reasoned(ask, fields)
	if !reasoned.Send || reasoned.Off {
		return nil, nil
	}
	efforts := facts.EffortsFor(fieldReasoningEffort)
	if len(efforts) == 0 {
		efforts = configEfforts
	}
	effort := provider.ClampEffort(cmp.Or(reasoned.Effort, "medium"), efforts, nil)
	config := map[string]any{"type": "enabled"}
	if facts.Sends(fieldReasoningEffort) {
		config["maxReasoningEffort"] = effort
	}
	return map[string]any{fieldReasoningConfig: config}, nil
}

// body builds the complete Converse request payload with messages, system prompt, tools, reasoning, and cache markers.
func (c *client) body(p *prepared, tools []map[string]any) map[string]any {
	facts := p.call.Facts
	// Omit tools when the model does not support them or when tool_choice is "none".
	sent := tools
	switch {
	case len(tools) == 0:
	case facts.Tools == provider.No:
		log.Warn().Str("model", p.model).Msg("Omitting tools because the provider does not support them for this model")
		sent = nil
	case p.chosen.kind == "none":
		sent = nil
	}
	system, turns := convert(p.request.Messages, c.route.Provider, p.foundation, facts, len(sent) == 0)
	marked := map[string]bool{}
	if p.cache != "" && !transport.OneShot(p.request, sent) && facts.Caching != provider.No && facts.Sends(transport.FieldCacheMarkers) {
		for _, placement := range placements {
			if facts.Sends(markerField(placement)) {
				marked[placement] = true
			}
		}
	}
	p.knowledge.Marked = len(marked) > 0
	inference := map[string]any{}
	if p.request.MaxTokens > 0 {
		inference["maxTokens"] = p.knowledge.OutputCap(p.request.MaxTokens, 0)
	}
	body := map[string]any{"messages": turns}
	if len(system) > 0 {
		if marked["system"] {
			system = append(system, cachePoint(p.cache))
		}
		body["system"] = system
	}
	if temperature := p.spec.Temperature(facts, p.request.Temperature); temperature != nil {
		inference["temperature"] = *temperature
	}
	if len(sent) > 0 {
		specs := toolSpecs(sent)
		if marked["tools"] {
			specs = append(specs, cachePoint(p.cache))
		}
		config := map[string]any{"tools": specs}
		if choice := converseChoice(p.chosen, p.aliases); choice != nil {
			config["toolChoice"] = choice
		}
		body["toolConfig"] = config
	}
	if marked["messages"] && len(turns) >= 2 {
		turn := turns[len(turns)-2].(map[string]any)
		if content, ok := turn["content"].([]any); ok && len(content) > 0 {
			turn["content"] = append(content, cachePoint(p.cache))
		}
	}
	fields, settings := reasoning(facts, p.call.Ask, p.request.MaxTokens)
	if len(fields) > 0 {
		body["additionalModelRequestFields"] = fields
	}
	for k, v := range settings {
		if v == nil {
			delete(inference, k)
		} else {
			inference[k] = v
		}
	}
	if len(inference) > 0 {
		body["inferenceConfig"] = inference
	}
	return body
}
