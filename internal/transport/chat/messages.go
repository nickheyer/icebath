package chat

import (
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Reasoning field names accepted when replaying assistant messages.
const (
	reasoningContent = "reasoning_content"
	reasoningField   = "reasoning"
	reasoningDetails = "reasoning_details"
)

// carried stores opaque provider fields from a reply so they can be replayed to the issuing provider.
type carried struct {
	// Raw reply content preserved when display scrubbing altered the stored message text.
	Content string `json:"content,omitempty"`
	// Raw provider reasoning preserved when it differs from stored reasoning text.
	Reasoning string `json:"reasoning_content,omitempty"`
	// Structured reasoning entries preserved verbatim for replay.
	Details []any `json:"reasoning_details,omitempty"`
	// Thought signature for the message and per-tool-call signatures keyed by call ID.
	Signature string                 `json:"thought_signature,omitempty"`
	Calls     map[string]callCarried `json:"tool_calls,omitempty"`
	// Provider, model, and optional account identifying where signatures originated.
	Issuer string `json:"issuer,omitempty"`
	// Provider-specific carrier fields such as Copilot reasoning_opaque and reasoning_text.
	Fields map[string]string `json:"fields,omitempty"`
}

// callCarried stores per-call thought signatures and extra_content for replay.
type callCarried struct {
	Signature string `json:"thought_signature,omitempty"`
	Extra     any    `json:"extra_content,omitempty"`
}

// Default tool call ID lengths for short-ID providers and alphanumeric ID normalization.
const (
	shortLength = 9
	plainLength = 24
)

// idLength returns the target tool call ID length for the route, or 0 to preserve IDs verbatim.
func idLength(p *prepared) int {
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

// shortID returns a fixed-length base62 hash of id, or id unchanged if it already matches that format and length.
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

// carriers returns the reasoning fields accepted on assistant replay for this route after filtering out refused fields.
func carriers(route provider.Route, p *prepared) []string {
	set := p.spec.Carriers
	if set == nil {
		set = p.hosted.Carriers
	}
	if set == nil {
		set = []string{reasoningContent}
		if models.Local(route.BaseURL) {
			set = append(set, reasoningField)
		}
	}
	if len(set) > 0 && !slices.Contains(set, reasoningDetails) && (p.spec.NativeReasoningDetailsType != "" || p.hosted.NativeReasoningDetailsType != "") {
		set = append(slices.Clone(set), reasoningDetails)
	}
	return slices.DeleteFunc(slices.Clone(set), func(field string) bool { return !p.call.Facts.Sends(provider.CarrierField(field)) })
}

// echoed returns reasoning fields required on every replayed assistant message, even when empty.
func echoed(p *prepared) []string {
	var out []string
	for _, field := range []string{reasoningContent, reasoningField, reasoningDetails} {
		if remedy, ok := p.call.Facts.Remedy(transport.EchoField(field)); ok && remedy.Kind == provider.RemedyOn {
			out = append(out, field)
		}
	}
	return out
}

// issuer builds the signature origin key so thought signatures are replayed only to the issuing provider, model, and Code Assist account.
func issuer(route provider.Route, model string) string {
	if route.Resolved != nil && route.Resolved.Assist != nil {
		return route.Provider + "\x00" + model + "\x00" + route.Account
	}
	return route.Provider + "\x00" + model
}

// messages converts session messages into chat completions wire payloads.
func messages(route provider.Route, p *prepared) []map[string]any {
	r := newReplaying(route, p)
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

// Standard structural keys preserved even when custom message keys are filtered.
var (
	messageKeys  = []string{"role", "content", "tool_calls", "tool_call_id"}
	callKeys     = []string{"id", "type", "function"}
	functionKeys = []string{"name", "arguments"}
)

// untaught strips optional message, tool call, and function keys rejected by learned model refusals.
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

// replays tracks which thought signatures can be replayed to the target provider and model.
type replays struct {
	issuer                    string
	message, calls, functions bool
}

// replaying configures how assistant messages are serialized on replay for a prepared request.
type replaying struct {
	set, pad []string
	signs    replays
	length   int
	replay   func(map[string]string) map[string]string
}

func newReplaying(route provider.Route, p *prepared) replaying {
	set, pad := carriers(route, p), echoed(p)
	// Echo reasoning_content across all turns when configured, unless the route rejects it.
	if p.call.Config.GetBool(transportconfig.ReasoningEcho) && slices.Contains(set, reasoningContent) && !slices.Contains(pad, reasoningContent) {
		pad = append(pad, reasoningContent)
	}
	for _, field := range pad {
		if !slices.Contains(set, field) {
			set = append(slices.Clone(set), field)
		}
	}
	facts := p.call.Facts
	r := replaying{set: set, pad: pad, length: idLength(p), signs: replays{issuer: issuer(route, p.request.Model),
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

// id normalizes a tool call ID to the route's required length.
func (r replaying) id(id string) string {
	if r.length > 0 {
		return shortID(id, r.length)
	}
	return id
}

// assistant serializes a stored assistant message with its replayable reasoning, signatures, and tool calls.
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

// content formats message text and attached media as either a plain string or multipart content blocks.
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

// thoughtSignature extracts a non-empty thought_signature from extra_content.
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
