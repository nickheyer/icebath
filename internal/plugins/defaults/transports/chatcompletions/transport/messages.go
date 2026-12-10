package transport

import (
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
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
// reasoning too for a server on this network. reasoning_details as well for a kind whose replies carry its own detail entries. A field a
// refusal taught the model to take in no message is left out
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
	return slices.DeleteFunc(slices.Clone(set), func(field string) bool { return !p.call.Facts.Sends(provider.CarrierField(field)) })
}

// echoed returns the reasoning fields every replayed assistant turn carries, empty when the reply had none: each field the request's facts
// say every turn carries, as the settings, the kind or a refusal of a turn without it states.
func (c *client) echoed(p *prepared) []string {
	var out []string
	for _, field := range []string{reasoningContent, reasoningField, reasoningDetails} {
		if remedy, ok := p.call.Facts.Remedy(transport.EchoField(field)); ok && remedy.Kind == provider.RemedyOn {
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
func (c *client) messages(p *prepared) []map[string]any {
	r := c.replaying(p)
	out := make([]map[string]any, 0, len(p.request.Messages))
	for _, m := range p.request.Messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			out = append(out, map[string]any{"role": "system", "content": m.GetText()})
		case sessionsv1.Role_ROLE_USER:
			out = append(out, map[string]any{"role": "user", "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, map[string]any{"role": "tool", "tool_call_id": r.id(m.GetToolCallId()), "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_ASSISTANT:
			out = append(out, r.assistant(m))
		}
	}
	for _, message := range out {
		untaught(message, p.call.Facts)
	}
	return out
}

// Keys a message, a tool call and its function are made of, which no refusal takes out
var (
	messageKeys  = []string{"role", "content", "tool_calls", "tool_call_id"}
	callKeys     = []string{"id", "type", "function"}
	functionKeys = []string{"name", "arguments"}
)

// untaught takes out of a message each key a refusal taught the model to take in no message, under messages.<key>,
// messages.tool_calls.<key> or messages.tool_calls.function.<key>, never a key the message is made of
func untaught(message map[string]any, facts provider.Facts) {
	for key := range message {
		if !slices.Contains(messageKeys, key) && !facts.Sends("messages."+key) {
			delete(message, key)
		}
	}
	calls, _ := message["tool_calls"].([]any)
	for _, item := range calls {
		call, _ := item.(map[string]any)
		for key := range call {
			if !slices.Contains(callKeys, key) && !facts.Sends("messages.tool_calls."+key) {
				delete(call, key)
			}
		}
		function, _ := call["function"].(map[string]any)
		for key := range function {
			if !slices.Contains(functionKeys, key) && !facts.Sends("messages.tool_calls.function."+key) {
				delete(function, key)
			}
		}
	}
}

// replays says which of the signatures a reply came with go back with it: those the same provider and model gave, in each place the
// provider has not refused them.
type replays struct {
	issuer                    string
	message, calls, functions bool
}

// How a request's wire replays its assistant messages: the reasoning fields the route reads, with those every turn carries even when empty,
// the signatures that go back, the length of the tool call ids and the carriers the kind wants back
type replaying struct {
	set, pad []string
	signs    replays
	length   int
	replay   func(map[string]string) map[string]string
}

func (c *client) replaying(p *prepared) replaying {
	set, pad := c.carriers(p), c.echoed(p)
	// The setting has every turn carry reasoning_content where the route reads it, never on a route that reads it nowhere or refused it
	if p.call.Config.GetBool(transportconfig.ReasoningEcho) && slices.Contains(set, reasoningContent) && !slices.Contains(pad, reasoningContent) {
		pad = append(pad, reasoningContent)
	}
	for _, field := range pad {
		if !slices.Contains(set, field) {
			set = append(slices.Clone(set), field)
		}
	}
	facts := p.call.Facts
	r := replaying{set: set, pad: pad, length: c.idLength(p), signs: replays{issuer: issuer(c.route, p.request.Model),
		message: facts.Sends("messages.extra_content"), calls: facts.Sends("messages.tool_calls.extra_content"),
		functions: facts.Sends("messages.tool_calls.function.thought_signature")}}
	for _, spec := range []provider.Spec{p.spec, p.hosted} {
		if hook := spec.Replay; hook != nil {
			r.replay = func(kept map[string]string) map[string]string { return hook(p.call, kept) }
			break
		}
	}
	return r
}

// id returns a tool call id as the route takes it
func (r replaying) id(id string) string {
	if r.length > 0 {
		return shortID(id, r.length)
	}
	return id
}

// Replayed assistant message with the reasoning fields the route reads, those every turn carries even when empty, the signatures its own
// provider and model gave and the carriers its kind wants back
func (r replaying) assistant(m *sessionsv1.Message) map[string]any {
	kept := transport.Carried[carried](m, carrier)
	own := kept.Issuer == r.signs.issuer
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
		if !slices.Contains(r.set, field) {
			continue
		}
		switch {
		case strings.TrimSpace(reasoning) != "":
			out[field] = reasoning
		case slices.Contains(r.pad, field):
			out[field] = " "
		}
	}
	switch {
	case slices.Contains(r.set, reasoningDetails) && len(kept.Details) > 0:
		out[reasoningDetails] = kept.Details
	case slices.Contains(r.pad, reasoningDetails):
		out[reasoningDetails] = []any{}
	}
	if own && r.signs.message && kept.Signature != "" {
		out["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": kept.Signature}}
	}
	if r.replay != nil && len(kept.Fields) > 0 {
		for name, value := range r.replay(kept.Fields) {
			out[name] = value
		}
	}
	var calls []any
	for _, call := range m.GetToolCalls() {
		function := map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}
		entry := map[string]any{"id": r.id(call.GetId()), "type": "function", "function": function}
		if signature := kept.Calls[call.GetId()]; own {
			if r.signs.functions && signature.Signature != "" {
				function["thought_signature"] = signature.Signature
			}
			if r.signs.calls && signature.Extra != nil && thoughtSignature(signature.Extra) != "" {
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
