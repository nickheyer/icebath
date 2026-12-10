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

// Whether a reply is a router's timeout sentinel sent as an answer
func shim(content string, calls int, usage map[string]any) bool {
	if strings.TrimSpace(content) != routerShim || calls > 0 {
		return false
	}
	return usageOf(usage, "") == nil || usageOf(usage, "").Output <= 0
}

// Reply of a chat completion payload that came with a success status
func (c *client) normalize(p *prepared, payload map[string]any, header http.Header) (*provider.Response, error) {
	return c.reply(p, payload, header, http.StatusOK)
}

// Reply of a chat completion payload, a streamed one put together or one that came whole, with the status and headers of its answer. A
// payload with no choice is refused
func (c *client) reply(p *prepared, payload map[string]any, header http.Header, status int) (*provider.Response, error) {
	if choices, _ := payload["choices"].([]any); len(choices) == 0 {
		return nil, p.refused.Empty("The provider sent back a reply with nothing in it. Send your message again.", nil)
	}
	return c.replied(p, payload, header, status)
}

// Reply of a chat completion payload as reply reads it, a payload with no choice read as an empty reply that stopped, for an answer whose
// usage counts whatever it holds, as a keep-alive replay's does. A router's stand-in for a reply is refused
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
		return nil, p.refused.Empty("A router in front of the provider gave up waiting and sent its own stand-in instead of a reply: "+routerShim+
			". Send your message again.", nil)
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
	// The model the provider says served the request, which a router may pick other than the one asked for, or the deployment a routing
	// proxy names in its headers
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

// sealed reports reasoning detail entries that came signed or as a native assistant carrier: thinking signed or redacted by its model, a
// summary of reasoning another model wrote, never the answer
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

// Detail types whose readable text is kept with the secrets in it masked, and the field holding it
var redactable = map[string]string{"reasoning.text": "text", "reasoning.summary": "summary", "thinking": "thinking"}

// Keys of a detail entry whose material the provider checks when it goes back
var opaqueKeys = []string{"signature", "encrypted_content", "data"}

// redacted returns a reasoning detail as the session keeps it: an unsigned entry's readable text with the secrets in it masked as a reply's
// text is, in a copy. A signed or opaque entry, or one with no readable text, is the entry itself, since providers check it byte for byte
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

// Reasoning a reply shows, each part once: its plain and reasoning_content fields, the text of its detail entries, otherwise the thinking
// blocks of its content parts, otherwise the reasoning tags in its text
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

// Stored message of a reply: the text the user was shown, the reasoning, the calls, and what the provider wants back on replay
func (c *client) message(p *prepared, content, reasoning string, calls []*sessionsv1.ToolCall, kept carried) *sessionsv1.Message {
	scrub := transport.NewScrubber()
	visible := strings.TrimLeft(scrub.Feed(content)+scrub.Flush(), "\n")
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: visible, Reasoning: reasoning, ToolCalls: calls}
	// The copies of the reply's text and reasoning kept for replay have the secrets in them masked, as the stored text and reasoning do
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

// Where each count of a usage report may be found, the first one there winning
var (
	promptCounts     = [][]string{{"prompt_tokens"}, {"input_tokens"}}
	outputCounts     = [][]string{{"completion_tokens"}, {"output_tokens"}}
	cacheReadCounts  = [][]string{{"prompt_tokens_details", "cached_tokens"}, {"cache_read_input_tokens"}, {"prompt_cache_hit_tokens"}, {"cached_tokens"}}
	cacheWriteCounts = [][]string{{"prompt_tokens_details", "cache_write_tokens"}, {"prompt_tokens_details", "cache_creation_input_tokens"},
		{"cache_creation_input_tokens"}, {"cache_write_tokens"}}
	reasoningCounts = [][]string{{"completion_tokens_details", "reasoning_tokens"}, {"output_tokens_details", "reasoning_tokens"}}
)

// Tokens a usage report gives, the input counted without its cached part. nil without a report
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

// Where a usage report splits the cache writes of its reply by the lifetime the provider keeps them for, by lifetime: the split of the
// Messages API that a server passes on when a model of that API serves the request, and the split of the Responses API
var writeSplits = map[string][]string{
	"5m":  {"cache_creation", "ephemeral_5m_input_tokens"},
	"1h":  {"cache_creation", "ephemeral_1h_input_tokens"},
	"30m": {"input_tokens_details", "cache_write_tokens_details", "ttl_30m_tokens"},
	"12h": {"input_tokens_details", "cache_write_tokens_details", "ttl_12h_tokens"},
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
// first two and the last four messages with their content parts, and the last tool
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

// listOf returns a list of a body as a list of values, the messages and tools the wire builds as lists of objects among them. nil for any
// other value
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
