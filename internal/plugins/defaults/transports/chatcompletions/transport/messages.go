package transport

import (
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	chatconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/chatcompletions/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Reasoning fields an assistant message can be replayed with
const (
	reasoningContent = "reasoning_content"
	reasoningField   = "reasoning"
	reasoningDetails = "reasoning_details"
)

// What a reply carried beside its text and calls that its provider wants back when it is replayed
type carried struct {
	// Text of the reply as it came, with the reasoning blocks shown apart, when it differs from what the message shows
	Content string `json:"content,omitempty"`
	// Reasoning the provider sent in its own field, when it differs from what the message shows
	Reasoning string `json:"reasoning_content,omitempty"`
	// Structured reasoning entries, replayed as they came
	Details []any `json:"reasoning_details,omitempty"`
	// Thought signature of the reply, and those of its tool calls by id
	Signature string                 `json:"thought_signature,omitempty"`
	Calls     map[string]callCarried `json:"tool_calls,omitempty"`
	// Provider and model that gave the signatures, which go back to them alone
	Issuer string `json:"issuer,omitempty"`
	// Fields kinds declare their replies carry, such as Copilot's reasoning_opaque and reasoning_text, by name
	Fields map[string]string `json:"fields,omitempty"`
}

// Signature a tool call came with: the thought_signature of its function, and its extra_content
type callCarried struct {
	Signature string `json:"thought_signature,omitempty"`
	Extra     any    `json:"extra_content,omitempty"`
}

// Length of the tool call ids a kind that takes only short ones is sent, and of those a refusal asked letters and digits of without a length
const (
	shortLength = 9
	plainLength = 24
)

// idLength returns the length of the letters and digits the route's tool call ids are sent as: the kind's short ids, otherwise the length
// a refusal of the ids named. 0 sends them as they are.
func (c *client) idLength(p *prepared) int {
	if p.spec.ShortToolIDs || p.hosted.ShortToolIDs {
		return shortLength
	}
	remedy, ok := p.call.Facts.Remedy(transport.FieldToolCallIDs)
	if !ok || remedy.Kind != provider.RemedyValue {
		return 0
	}
	if n, ok := remedy.Value.(float64); ok && n > 0 {
		return int(n)
	}
	return plainLength
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// shortID returns a base62 digest of a tool call id of the length given, the id itself when it already is letters and digits that long.
func shortID(id string, length int) string {
	if id == "" || len(id) == length && strings.IndexFunc(id, func(r rune) bool { return !strings.ContainsRune(base62, r) }) < 0 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	n := new(big.Int).SetBytes(sum[:])
	out := make([]byte, length)
	for i := range out {
		var rem big.Int
		n.DivMod(n, big.NewInt(62), &rem)
		out[i] = base62[rem.Int64()]
	}
	return string(out)
}

// Reasoning fields the route reads back: the kind's, otherwise those of the kind claiming its address, otherwise reasoning_content, with
// reasoning too for a server on this network. reasoning_details as well for a kind whose replies carry its own detail entries
func (c *client) carriers(p *prepared) []string {
	set := p.spec.Carriers
	if set == nil {
		set = p.hosted.Carriers
	}
	if set == nil {
		set = []string{reasoningContent}
		if models.Local(c.route.BaseURL) {
			set = append(set, reasoningField)
		}
	}
	if len(set) > 0 && !slices.Contains(set, reasoningDetails) && (p.spec.NativeReasoningDetailsType != "" || p.hosted.NativeReasoningDetailsType != "") {
		set = append(slices.Clone(set), reasoningDetails)
	}
	return set
}

// echoed returns the reasoning fields every replayed assistant turn carries, empty when the reply had none: reasoning_content when the
// settings or the kind ask it, and each field a refusal of a turn without it named.
func (c *client) echoed(p *prepared, cfg *config.Config) []string {
	var out []string
	if cfg.GetBool(chatconfig.ReasoningEcho) || p.spec.EchoesReasoning || p.hosted.EchoesReasoning {
		out = append(out, reasoningContent)
	}
	for _, field := range []string{reasoningContent, reasoningField, reasoningDetails} {
		if remedy, ok := p.call.Facts.Remedy(transport.EchoField(field)); ok && remedy.Kind == provider.RemedyOn && !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	return out
}

// issuer returns what a reply's signatures are kept with, so they go back only to the provider and model that gave them, and for a Code
// Assist kind only to the account, whose signatures Google refuses from any other.
func issuer(route provider.Route, model string) string {
	if route.Resolved != nil && route.Resolved.Assist != nil {
		return route.Provider + "\x00" + model + "\x00" + route.Account
	}
	return route.Provider + "\x00" + model
}

// Messages of the request as the wire sends them
func (c *client) messages(p *prepared, cfg *config.Config) []map[string]any {
	set, pad := c.carriers(p), c.echoed(p, cfg)
	for _, field := range pad {
		if !slices.Contains(set, field) {
			set = append(slices.Clone(set), field)
		}
	}
	facts := p.call.Facts
	signs := replays{issuer: issuer(c.route, p.request.Model), message: facts.Sends("messages.extra_content"),
		calls: facts.Sends("messages.tool_calls.extra_content"), functions: facts.Sends("messages.tool_calls.function.thought_signature")}
	length := c.idLength(p)
	var replay func(map[string]string) map[string]string
	for _, spec := range []provider.Spec{p.spec, p.hosted} {
		if spec.Replay != nil {
			replay = func(kept map[string]string) map[string]string { return spec.Replay(p.call, kept) }
			break
		}
	}
	id := func(id string) string {
		if length > 0 {
			return shortID(id, length)
		}
		return id
	}
	out := make([]map[string]any, 0, len(p.request.Messages))
	for _, m := range p.request.Messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			out = append(out, map[string]any{"role": "system", "content": m.GetText()})
		case sessionsv1.Role_ROLE_USER:
			out = append(out, map[string]any{"role": "user", "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, map[string]any{"role": "tool", "tool_call_id": id(m.GetToolCallId()), "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_ASSISTANT:
			out = append(out, assistant(m, set, pad, signs, id, replay))
		}
	}
	return out
}

// replays says which of the signatures a reply came with go back with it: those the same provider and model gave, in each place the
// provider has not refused them.
type replays struct {
	issuer                    string
	message, calls, functions bool
}

// Replayed assistant message with the reasoning fields the route reads, those every turn carries even when empty, the signatures its own
// provider and model gave and the carriers its kind wants back
func assistant(m *sessionsv1.Message, set, pad []string, signs replays, id func(string) string,
	replay func(map[string]string) map[string]string) map[string]any {
	kept := transport.Carried[carried](m, carrier)
	own := kept.Issuer == signs.issuer
	text := m.GetText()
	if kept.Content != "" {
		text = kept.Content
	}
	out := map[string]any{"role": "assistant", "content": text}
	if text == "" && len(m.GetToolCalls()) > 0 {
		out["content"] = nil
	}
	reasoning := kept.Reasoning
	if strings.TrimSpace(reasoning) == "" {
		reasoning = m.GetReasoning()
	}
	for _, field := range []string{reasoningContent, reasoningField} {
		if !slices.Contains(set, field) {
			continue
		}
		switch {
		case strings.TrimSpace(reasoning) != "":
			out[field] = reasoning
		case slices.Contains(pad, field):
			out[field] = " "
		}
	}
	switch {
	case slices.Contains(set, reasoningDetails) && len(kept.Details) > 0:
		out[reasoningDetails] = kept.Details
	case slices.Contains(pad, reasoningDetails):
		out[reasoningDetails] = []any{}
	}
	if own && signs.message && kept.Signature != "" {
		out["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": kept.Signature}}
	}
	if replay != nil && len(kept.Fields) > 0 {
		for name, value := range replay(kept.Fields) {
			out[name] = value
		}
	}
	var calls []any
	for _, call := range m.GetToolCalls() {
		function := map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}
		entry := map[string]any{"id": id(call.GetId()), "type": "function", "function": function}
		if signature := kept.Calls[call.GetId()]; own {
			if signs.functions && signature.Signature != "" {
				function["thought_signature"] = signature.Signature
			}
			if signs.calls && signature.Extra != nil && thoughtSignature(signature.Extra) != "" {
				entry["extra_content"] = signature.Extra
			}
		}
		calls = append(calls, entry)
	}
	if len(calls) > 0 {
		out["tool_calls"] = calls
	}
	return out
}

// Text of a message, or its text and its pictures and videos as parts
func content(text string, media []*sessionsv1.Media) any {
	if len(media) == 0 {
		return text
	}
	parts := []any{map[string]any{"type": "text", "text": text}}
	for _, item := range media {
		address := "data:" + item.GetMimeType() + ";base64," + base64.StdEncoding.EncodeToString(item.GetData())
		kind := "image_url"
		if strings.HasPrefix(item.GetMimeType(), "video/") {
			kind = "video_url"
		}
		parts = append(parts, map[string]any{"type": kind, kind: map[string]any{"url": address}})
	}
	return parts
}

// Thought signature of an extra_content record, under google or at its top
func thoughtSignature(extra any) string {
	object, ok := extra.(map[string]any)
	if !ok {
		return ""
	}
	if google, ok := object["google"].(map[string]any); ok {
		signature, _ := google["thought_signature"].(string)
		if strings.TrimSpace(signature) == "" {
			return ""
		}
		return signature
	}
	signature, _ := object["thought_signature"].(string)
	if strings.TrimSpace(signature) == "" {
		return ""
	}
	return signature
}
