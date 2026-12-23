package transport

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// finishes maps Anthropic stop reasons to normalized finish reasons, built on first use.
var finishes = sync.OnceValue(func() map[string]string {
	return map[string]string{"end_turn": "stop", "tool_use": "tool_calls", "max_tokens": "length", "stop_sequence": "stop",
		"refusal": "content_filter", "model_context_window_exceeded": "length"}
})

// inbound maps a wire tool name back to the internal tool name.
func (p *prepared) inbound(name string) string {
	if p.subscription {
		name = fromWire(name, p.known)
	}
	if original, ok := p.aliases[name]; ok {
		return original
	}
	return name
}

// normalize parses a Messages response payload and returns an empty-reply error if content is missing unexpectedly. A reply the output
// limit ended before any content is a cut reply, which the caller continues with more room, and not an empty one to resend unchanged.
func (c *client) normalize(p *prepared, message map[string]any, header http.Header, status int) (*provider.Response, error) {
	content, ok := message["content"].([]any)
	stop := transport.Text(message["stop_reason"])
	if !ok || len(content) == 0 && stop != "end_turn" && stop != "refusal" && finishes()[stop] != "length" {
		return nil, p.refused.Empty("The provider returned an empty reply. Resend your message.", nil)
	}
	return c.replied(p, message, header, status), nil
}

// replied converts a Messages response payload into a provider.Response without rejecting empty content.
func (c *client) replied(p *prepared, message map[string]any, header http.Header, status int) *provider.Response {
	content, _ := message["content"].([]any)
	stop := transport.Text(message["stop_reason"])
	// Ignore tool_use blocks emitted before a server-side fallback block.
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
				// Mask secrets in unsigned thinking text while keeping signed blocks intact for signature verification.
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
	if mapped, ok := finishes()[stop]; ok {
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
		// Record total reasoning tokens so future replays account for signed thinking expansion.
		if signed {
			reply.ReasoningTokens = response.Usage.Reasoning
		}
	}
	return response
}

// writeSplits locates per-TTL cache write token counts in usage payloads, built on first use.
var writeSplits = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"5m":  {"cache_creation", "ephemeral_5m_input_tokens"},
		"1h":  {"cache_creation", "ephemeral_1h_input_tokens"},
		"30m": {"input_tokens_details", "cache_write_tokens_details", "ttl_30m_tokens"},
		"12h": {"input_tokens_details", "cache_write_tokens_details", "ttl_12h_tokens"},
	}
})

// writesOf extracts per-TTL cache write counts from a usage object.
func writesOf(usage map[string]any) provider.Writes {
	var writes provider.Writes
	splits := writeSplits()
	for i, tier := range provider.WriteTiers {
		var value any = usage
		for _, key := range splits[tier] {
			object, _ := value.(map[string]any)
			value = object[key]
		}
		if n, ok := value.(float64); ok && n > 0 {
			writes[i] = int64(n)
		}
	}
	return writes
}

// shortened detects when a provider downgrades 1h cache writes to 5m and records a 5m cache TTL remedy.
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
		Msg("Provider downgraded 1h prompt cache write to 5m; pinning cache TTL to 5m for this model")
}

// asksHour reports whether any cache_control marker in the request asks for a 1h TTL.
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

// thinkingTokens extracts reasoning token counts from usage details.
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

// declined extracts a refusal explanation or category from stop_details.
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
