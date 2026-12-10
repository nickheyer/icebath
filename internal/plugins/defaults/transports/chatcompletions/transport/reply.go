package transport

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shim reports whether the response is an upstream router's timeout placeholder.
func shim(content string, calls int, usage map[string]any) bool {
	if strings.TrimSpace(content) != routerShim || calls > 0 {
		return false
	}
	return usageOf(usage, "") == nil || usageOf(usage, "").Output <= 0
}

// normalize converts a successful chat completion payload into a provider response.
func (c *client) normalize(p *prepared, payload map[string]any, header http.Header) (*provider.Response, error) {
	return c.reply(p, payload, header, http.StatusOK)
}

// reply parses a chat completion payload and rejects responses that contain no choices.
func (c *client) reply(p *prepared, payload map[string]any, header http.Header, status int) (*provider.Response, error) {
	if choices, _ := payload["choices"].([]any); len(choices) == 0 {
		return nil, p.refused.Empty("Provider returned an empty response. Please try again.", nil)
	}
	return c.replied(p, payload, header, status)
}

// replied parses a chat completion payload, accepting empty choices when called for bounded replay usage accounting.
func (c *client) replied(p *prepared, payload map[string]any, header http.Header, status int) (*provider.Response, error) {
	var choice map[string]any
	if choices, _ := payload["choices"].([]any); len(choices) > 0 {
		choice, _ = choices[0].(map[string]any)
	}
	message, _ := choice["message"].(map[string]any)
	if message == nil {
		message = map[string]any{}
	}
	finish := finishOf(choice["finish_reason"])
	finish = cmp.Or(finish, "stop")
	var calls []*sessionsv1.ToolCall
	kept := carried{Calls: map[string]callCarried{}, Fields: map[string]string{}}
	list, _ := message["tool_calls"].([]any)
	for i, raw := range list {
		call, _ := raw.(map[string]any)
		function, _ := call["function"].(map[string]any)
		if function == nil || function["name"] == nil {
			continue
		}
		name, _ := function["name"].(string)
		name = p.unaliased(name)
		arguments := "{}"
		switch a := function["arguments"].(type) {
		case nil:
		case string:
			arguments = a
		default:
			encoded, _ := json.Marshal(a)
			arguments = string(encoded)
		}
		id := strings.TrimSpace(deltaID(call["id"]))
		id = cmp.Or(id, transport.CallID(name, arguments, i))
		calls = append(calls, &sessionsv1.ToolCall{Id: id, Name: name, Arguments: arguments})
		signature, _ := function["thought_signature"].(string)
		if extra := call["extra_content"]; extra != nil || signature != "" {
			kept.Calls[id] = callCarried{Signature: signature, Extra: extra}
		}
	}
	tier, _ := payload["service_tier"].(string)
	usage, _ := payload["usage"].(map[string]any)
	content := message["content"]
	if refusal, _ := message["refusal"].(string); strings.TrimSpace(refusal) != "" && strings.TrimSpace(flatten(content)) == "" && len(calls) == 0 {
		content = refusal
		if finish == "stop" {
			finish = "content_filter"
		}
	}
	text := flatten(content)
	if shim(text, len(calls), usage) {
		return nil, p.refused.Empty("An upstream router timed out and returned a placeholder error: "+routerShim+
			". Please try again.", nil)
	}
	plain, _ := message[reasoningField].(string)
	if plain == "" {
		for _, key := range p.texts {
			if value, ok := message[key].(string); ok && value != "" {
				plain = value
				break
			}
		}
	}
	reasoning, _ := message[reasoningContent].(string)
	details, _ := message[reasoningDetails].([]any)
	for _, detail := range details {
		if object, ok := detail.(map[string]any); ok {
			kept.Details = append(kept.Details, redacted(p.call.Config, object))
		}
	}
	kept.Signature = thoughtSignature(message["extra_content"])
	for _, key := range slices.Concat(p.opaque, p.texts) {
		if value, ok := message[key].(string); ok && value != "" {
			kept.Fields[key] = value
		}
	}
	kept.Reasoning = cmp.Or(reasoning, plain)
	shown := extractReasoning(plain, reasoning, details, content)
	// Extract the actual model or deployment that served the request from the payload or response headers.
	served, _ := payload["model"].(string)
	names := p.spec.ServedHeaders
	if p.hosted.Name != p.spec.Name {
		names = slices.Concat(names, p.hosted.ServedHeaders)
	}
	id, _ := payload["id"].(string)
	return &provider.Response{Message: c.message(p, text, shown, calls, kept), FinishReason: finish, Usage: usageOf(usage, tier),
		Header: header, Model: transport.Served(header, status, served, names), ID: id, Upstream: transport.Upstream(payload),
		Sealed: sealed(details)}, nil
}

// sealed reports whether details include signed/redacted thinking blocks or native assistant markers.
func sealed(details []any) bool {
	return slices.ContainsFunc(details, func(item any) bool {
		detail, ok := item.(map[string]any)
		if !ok {
			return false
		}
		kind, _ := detail["type"].(string)
		return (kind == "thinking" || kind == "redacted_thinking") && (config.Truthy(detail["signature"]) || config.Truthy(detail["data"])) ||
			strings.HasSuffix(kind, ".native_assistant")
	})
}

// redactable maps detail types with readable text to their text field name.
var redactable = map[string]string{"reasoning.text": "text", "reasoning.summary": "summary", "thinking": "thinking"}

// opaqueKeys lists detail fields verified byte-for-byte by providers on replay.
var opaqueKeys = []string{"signature", "encrypted_content", "data"}

// redacted masks secrets in unsigned readable detail entries while leaving signed or opaque entries untouched.
func redacted(cfg *config.Config, detail map[string]any) map[string]any {
	if slices.ContainsFunc(opaqueKeys, func(key string) bool { return config.Truthy(detail[key]) }) {
		return detail
	}
	kind, _ := detail["type"].(string)
	key, ok := redactable[kind]
	if !ok {
		return detail
	}
	text, _ := detail[key].(string)
	if text == "" {
		return detail
	}
	masked := terminal.RedactReply(cfg, text)
	if masked == text {
		return detail
	}
	out := maps.Clone(detail)
	out[key] = masked
	return out
}

// extractReasoning collects unique reasoning segments from explicit fields, details, content blocks, or inline tags.
func extractReasoning(plain, reasoning string, details []any, content any) string {
	var parts []string
	add := func(text string) {
		if text != "" && !slices.Contains(parts, text) {
			parts = append(parts, text)
		}
	}
	add(plain)
	add(reasoning)
	for _, d := range details {
		detail, ok := d.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"summary", "thinking", "content", "text"} {
			if !empty(detail[key]) {
				add(flatten(detail[key]))
				break
			}
		}
	}
	if list, ok := content.([]any); ok && len(parts) == 0 {
		for _, b := range list {
			block, ok := b.(map[string]any)
			if !ok || block["type"] != "thinking" {
				continue
			}
			value := block["thinking"]
			if empty(value) {
				value = block["text"]
			}
			add(strings.TrimSpace(flatten(value)))
		}
	}
	if text, ok := content.(string); ok && len(parts) == 0 {
		add(transport.InlineReasoning(text))
	}
	return strings.Join(parts, "\n\n")
}

// message builds the stored assistant message, redacting secrets in preserved replay fields.
func (c *client) message(p *prepared, content, reasoning string, calls []*sessionsv1.ToolCall, kept carried) *sessionsv1.Message {
	scrub := transport.NewScrubber()
	visible := strings.TrimLeft(scrub.Feed(content)+scrub.Flush(), "\n")
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: visible, Reasoning: reasoning, ToolCalls: calls}
	// Redact secrets in preserved replay fields to match stored message text and reasoning.
	cfg := p.call.Config
	if visible != content {
		kept.Content = terminal.RedactReply(cfg, content)
	}
	if kept.Reasoning == reasoning {
		kept.Reasoning = ""
	} else if strings.TrimSpace(kept.Reasoning) != "" {
		kept.Reasoning = terminal.RedactReply(cfg, kept.Reasoning)
	}
	if len(kept.Calls) == 0 {
		kept.Calls = nil
	}
	if len(kept.Fields) == 0 {
		kept.Fields = nil
	}
	if kept.Signature != "" || kept.Calls != nil {
		kept.Issuer = issuer(c.route, p.request.Model)
	}
	if kept.Content != "" || kept.Reasoning != "" || len(kept.Details) > 0 || kept.Signature != "" || kept.Calls != nil || kept.Fields != nil {
		if raw, err := json.Marshal(kept); err == nil {
			message.Carriers = map[string][]byte{carrier: raw}
		}
	}
	return message
}

// Field paths checked in priority order when extracting token usage counts.
var (
	promptCounts     = [][]string{{"prompt_tokens"}, {"input_tokens"}}
	outputCounts     = [][]string{{"completion_tokens"}, {"output_tokens"}}
	cacheReadCounts  = [][]string{{"prompt_tokens_details", "cached_tokens"}, {"cache_read_input_tokens"}, {"prompt_cache_hit_tokens"}, {"cached_tokens"}}
	cacheWriteCounts = [][]string{{"prompt_tokens_details", "cache_write_tokens"}, {"prompt_tokens_details", "cache_creation_input_tokens"},
		{"cache_creation_input_tokens"}, {"cache_write_tokens"}}
	reasoningCounts = [][]string{{"completion_tokens_details", "reasoning_tokens"}, {"output_tokens_details", "reasoning_tokens"}}
)

// usageOf parses token usage counts from report, excluding cached tokens from Input.
func usageOf(report map[string]any, tier string) *provider.Usage {
	if len(report) == 0 {
		return nil
	}
	count := func(paths [][]string) int64 {
		for _, path := range paths {
			var value any = report
			for _, key := range path {
				object, _ := value.(map[string]any)
				value = object[key]
			}
			if n, ok := value.(float64); ok && n != 0 {
				return int64(n)
			}
		}
		return 0
	}
	u := &provider.Usage{Output: count(outputCounts), CacheRead: count(cacheReadCounts), CacheWrite: count(cacheWriteCounts),
		Reasoning: count(reasoningCounts), Tier: strings.ToLower(tier)}
	u.Input = max(count(promptCounts)-u.CacheRead-u.CacheWrite, 0)
	for i, lifetime := range provider.WriteTiers {
		if n := count([][]string{writeSplits[lifetime]}); n > 0 {
			u.Writes[i] = n
		}
	}
	return u
}

// writeSplits maps cache TTL labels to their token breakdown paths in Messages and Responses usage payloads.
var writeSplits = map[string][]string{
	"5m":  {"cache_creation", "ephemeral_5m_input_tokens"},
	"1h":  {"cache_creation", "ephemeral_1h_input_tokens"},
	"30m": {"input_tokens_details", "cache_write_tokens_details", "ttl_30m_tokens"},
	"12h": {"input_tokens_details", "cache_write_tokens_details", "ttl_12h_tokens"},
}

// shortened records a 5-minute cache TTL preference when a 1-hour cache request is billed at the 5-minute tier.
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
		Msg("Provider downgraded 1h prompt cache write to 5m; using 5m for subsequent requests to this model")
}

// asksHour reports whether any cache_control marker in body requests a 1-hour TTL.
func asksHour(body map[string]any) bool {
	messages, tools := listOf(body["messages"]), listOf(body["tools"])
	for _, block := range slices.Concat(messages[:min(2, len(messages))], messages[max(0, len(messages)-4):], tools[max(0, len(tools)-1):]) {
		object, _ := block.(map[string]any)
		for _, part := range append([]any{object}, listOf(object["content"])...) {
			holder, _ := part.(map[string]any)
			if marker, ok := holder["cache_control"].(map[string]any); ok && marker["ttl"] == transportconfig.CacheLong {
				return true
			}
		}
	}
	return false
}

// listOf converts []any or []map[string]any fields into a uniform []any slice.
func listOf(value any) []any {
	switch list := value.(type) {
	case []any:
		return list
	case []map[string]any:
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = item
		}
		return out
	}
	return nil
}
