package transport

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Stop reasons as finish reasons
var finishes = map[string]string{"end_turn": "stop", "tool_use": "tool_calls", "max_tokens": "length", "stop_sequence": "stop",
	"refusal": "content_filter", "model_context_window_exceeded": "length"}

// Name a tool call came back under, as the agent knows the tool
func (p *prepared) inbound(name string) string {
	if p.subscription {
		name = fromWire(name, p.known)
	}
	if original, ok := p.aliases[name]; ok {
		return original
	}
	return name
}

// Reply of a Messages payload: its text, its thinking, its tool calls, and the blocks replayed with it. A payload with no content is
// refused unless it ended its turn or was a refusal
func (c *client) normalize(p *prepared, message map[string]any, header http.Header, status int) (*provider.Response, error) {
	content, ok := message["content"].([]any)
	stop := transport.Text(message["stop_reason"])
	if !ok || len(content) == 0 && stop != "end_turn" && stop != "refusal" {
		return nil, p.refused.Empty("The provider sent back a reply with nothing in it. Send your message again.", nil)
	}
	return c.replied(p, message, header, status), nil
}

// Reply of a Messages payload whatever content it holds, as normalize reads it, for an answer whose usage counts even when the output cap
// left it no content, as a keep-alive replay's does
func (c *client) replied(p *prepared, message map[string]any, header http.Header, status int) *provider.Response {
	content, _ := message["content"].([]any)
	stop := transport.Text(message["stop_reason"])
	// Blocks before the last fallback block are the refused model's, whose tool calls are not made
	edge := -1
	for i, b := range content {
		if kind(b) == "fallback" {
			edge = i
		}
	}
	var texts, thoughts []string
	var details, ordered []any
	var calls []*sessionsv1.ToolCall
	signed, used := false, false
	for i, b := range content {
		block, ok := b.(map[string]any)
		if !ok {
			continue
		}
		clean := sanitize(block)
		switch transport.Text(block["type"]) {
		case "text":
			texts = append(texts, transport.Text(block["text"]))
		case "thinking", "redacted_thinking":
			if block["type"] == "thinking" {
				thoughts = append(thoughts, transport.Text(block["thinking"]))
			}
			if clean != nil {
				// Readable thinking no signature seals is kept with the secrets in it masked as the reply's text is. A provider checks a signed
				// block byte for byte, so it stays as it came
				if clean["type"] == "thinking" && transport.Text(clean["signature"]) == "" {
					clean["thinking"] = terminal.RedactReply(p.call.Config, transport.Text(clean["thinking"]))
				}
				details = append(details, clean)
				signed = signed || transport.Text(clean["signature"]) != "" || transport.Text(clean["data"]) != ""
			}
		case "tool_use":
			if i <= edge {
				clean = nil
				break
			}
			used = true
			input := block["input"]
			if input == nil {
				input = map[string]any{}
			}
			args, err := json.Marshal(input)
			if err != nil {
				args = []byte("{}")
			}
			calls = append(calls, &sessionsv1.ToolCall{Id: transport.Text(block["id"]), Name: p.inbound(transport.Text(block["name"])), Arguments: string(args)})
		}
		if clean != nil {
			ordered = append(ordered, clean)
		}
	}
	finish := "stop"
	if mapped, ok := finishes[stop]; ok {
		finish = mapped
	}
	if strings.EqualFold(transport.Text(message[guardrailAction]), "INTERVENED") {
		finish = "content_filter"
	}
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: strings.Join(texts, "\n"), Reasoning: strings.Join(thoughts, "\n\n"),
		ToolCalls: calls, FinishReason: finish}
	kept := carried{Details: details, Issuer: c.route.Provider}
	if signed && used {
		kept.Blocks = ordered
	}
	if len(kept.Details) > 0 || len(kept.Blocks) > 0 {
		if raw, err := json.Marshal(kept); err == nil {
			reply.Carriers = map[string][]byte{carrier: raw}
		}
	}
	model, _ := message["model"].(string)
	response := &provider.Response{Message: reply, FinishReason: finish, Header: header, Sealed: signed,
		Model: transport.Served(header, status, model, slices.Concat(p.spec.ServedHeaders, p.hosted.ServedHeaders)),
		ID:    transport.Text(message["id"]), Upstream: transport.Upstream(message)}
	if finish == "content_filter" {
		response.Declined = declined(message["stop_details"])
	}
	if usage, ok := message["usage"].(map[string]any); ok {
		count := func(key string) int64 { n, _ := usage[key].(float64); return int64(n) }
		response.Usage = &provider.Usage{Input: count("input_tokens"), CacheRead: count("cache_read_input_tokens"),
			CacheWrite: count("cache_creation_input_tokens"), Output: count("output_tokens"), Reasoning: thinkingTokens(usage),
			Writes: writesOf(usage)}
		if usage["speed"] == "fast" {
			response.Usage.Tier = "fast"
		}
		// The provider re-expands signed thinking it gets back to the whole of it, so a replay costs the thinking the provider counted
		if signed {
			reply.ReasoningTokens = response.Usage.Reasoning
		}
	}
	return response
}

// Where a usage report splits the cache writes of its reply by the lifetime the provider keeps them for, by lifetime: the split of the
// Messages API, and the split of the Responses API that a server speaking another API may pass on
var writeSplits = map[string][]string{
	"5m":  {"cache_creation", "ephemeral_5m_input_tokens"},
	"1h":  {"cache_creation", "ephemeral_1h_input_tokens"},
	"30m": {"input_tokens_details", "cache_write_tokens_details", "ttl_30m_tokens"},
	"12h": {"input_tokens_details", "cache_write_tokens_details", "ttl_12h_tokens"},
}

// writesOf returns the cache writes of a usage report at each lifetime the report names them for, none where it names no split
func writesOf(usage map[string]any) provider.Writes {
	var writes provider.Writes
	for i, tier := range provider.WriteTiers {
		var value any = usage
		for _, key := range writeSplits[tier] {
			object, _ := value.(map[string]any)
			value = object[key]
		}
		if n, ok := value.(float64); ok && n > 0 {
			writes[i] = int64(n)
		}
	}
	return writes
}

// shortened learns that the provider keeps the model's prompt cache writes five minutes whatever lifetime a marker asks: a request whose
// markers asked an hour got a reply that counts its cache writes at five minutes and none at an hour. Later requests for the model then
// ask five minutes, which the provider keeps and prices
func shortened(known *transport.Model, body map[string]any, usage *provider.Usage) {
	if usage == nil || usage.Writes.Of(transportconfig.CacheShort) <= 0 || usage.Writes.Of(transportconfig.CacheLong) > 0 {
		return
	}
	if _, refused := known.Facts.Remedy(transport.FieldCacheTTL); refused || !asksHour(body) {
		return
	}
	known.Learn(func(learned *provider.Facts) {
		learned.Refuse(transport.FieldCacheTTL, provider.UseValue(transportconfig.CacheShort))
	})
	route := known.Route()
	log.Info().Str("provider", route.Provider).Str("model", route.Model).
		Msg("The provider kept a prompt cache write asked for an hour only five minutes, so later requests for the model ask five minutes")
}

// asksHour reports whether the cache markers of a body ask the provider to keep the prompt an hour, read where the planner places them: the
// system blocks, the first two and the last four messages with their content blocks, and the last tool
func asksHour(body map[string]any) bool {
	messages, _ := body["messages"].([]any)
	tools, _ := body["tools"].([]any)
	system, _ := body["system"].([]any)
	for _, block := range slices.Concat(system, messages[:min(2, len(messages))], messages[max(0, len(messages)-4):], tools[max(0, len(tools)-1):]) {
		object, _ := block.(map[string]any)
		parts, _ := object["content"].([]any)
		for _, part := range append([]any{object}, parts...) {
			holder, _ := part.(map[string]any)
			if marker, ok := holder["cache_control"].(map[string]any); ok && marker["ttl"] == transportconfig.CacheLong {
				return true
			}
		}
	}
	return false
}

// Tokens the reply spent thinking, as the usage names them in any of the shapes a server of the API reports: the whole thinking, never the
// summary a reply shows. 0 when the usage names none
func thinkingTokens(usage map[string]any) int64 {
	for _, path := range [][2]string{{"output_tokens_details", "thinking_tokens"}, {"output_tokens_details", "reasoning_tokens"},
		{"completion_tokens_details", "reasoning_tokens"}} {
		details, _ := usage[path[0]].(map[string]any)
		if n, _ := details[path[1]].(float64); n > 0 {
			return int64(n)
		}
	}
	return 0
}

// The provider's own words for a refusal it answered with a success status: the explanation its stop details give, else the category of
// the refusal. Empty when the stop details say neither
func declined(details any) string {
	stop, _ := details.(map[string]any)
	if explanation := strings.TrimSpace(transport.Text(stop["explanation"])); explanation != "" {
		return explanation
	}
	if category := strings.TrimSpace(transport.Text(stop["category"])); category != "" {
		return "provider refusal category: " + category
	}
	return ""
}
