package transport

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// carried stores reply metadata persisted for replay: encrypted reasoning and compaction items, message items, phase, call output indices, and custom tool call metadata.
type carried struct {
	Reasoning  []map[string]any  `json:"reasoning,omitempty"`
	Messages   []map[string]any  `json:"messages,omitempty"`
	Phase      string            `json:"phase,omitempty"`
	Calls      map[string]int    `json:"calls,omitempty"`
	CallKinds  map[string]string `json:"call_kinds,omitempty"`
	CallParams map[string]string `json:"call_params,omitempty"`
}

// outputIndex records an item's output position internally and is stripped before sending.
const outputIndex = "_codex_output_index"

// maxItemID is the maximum allowed length for a replayed item ID.
const maxItemID = 64

// assistantImage replaces inline images in assistant turns, which the API does not accept.
const assistantImage = "[Assistant image omitted during replay]"

// issuerOf returns the issuer identifier for encrypted items created on this endpoint.
func issuerOf(p *prepared) string {
	switch {
	case p.xai:
		return "xai_responses"
	case p.hosted.ResponsesIssuer != "":
		return p.hosted.ResponsesIssuer
	case p.codex:
		return "codex_backend"
	case strings.TrimSpace(p.route.BaseURL) == "":
		return "other"
	}
	return "other:" + provider.RouteAddress(strings.TrimSpace(p.route.BaseURL))
}

// issuerAccount records the provider/account that created an encrypted item and is stripped before sending.
const issuerAccount = "_issuer_account"

// accountOf returns the provider and account names for route.
func accountOf(route provider.Route) string {
	return route.Provider + "/" + route.Account
}

// digest returns the SHA-256 hex digest of an encrypted blob.
func digest(blob string) string {
	sum := sha256.Sum256([]byte(blob))
	return hex.EncodeToString(sum[:])
}

// placeOf returns an item's stored output index, or fallback if missing or invalid.
func placeOf(item map[string]any, fallback int) int {
	switch at := item[outputIndex].(type) {
	case json.Number:
		if n, err := at.Int64(); err == nil && n >= 0 && n < math.MaxInt32 {
			return int(n)
		}
	case float64:
		if at >= 0 && at == math.Trunc(at) && at < math.MaxInt32 {
			return int(at)
		}
	case int:
		if at >= 0 {
			return at
		}
	}
	return fallback
}

// callEntry resolves the key in a call-keyed carrier map for id, handling _dN deduplication suffixes.
func callEntry[V any](m map[string]V, id string) (string, bool) {
	if _, ok := m[id]; ok {
		return id, true
	}
	if i := strings.LastIndex(id, "_d"); i > 0 && i+2 < len(id) && strings.Trim(id[i+2:], "0123456789") == "" {
		_, ok := m[id[:i]]
		return id[:i], ok
	}
	return "", false
}

// callAt returns the output index for call ID, checking deduplicated suffixes if needed.
func (k carried) callAt(id string) (int, bool) {
	key, ok := k.callKey(id)
	return k.Calls[key], ok
}

// callKey resolves the carrier Calls map key for id, handling _dN deduplication suffixes.
func (k carried) callKey(id string) (string, bool) {
	return callEntry(k.Calls, id)
}

// callKind returns the recorded wire item type for call ID, or empty when it is a regular function_call.
func (k carried) callKind(id string) string {
	key, ok := callEntry(k.CallKinds, id)
	if !ok {
		return ""
	}
	return k.CallKinds[key]
}

// callParam returns the recorded single-parameter name wrapped for a custom tool call, or empty if unknown.
func (k carried) callParam(id string) string {
	key, ok := callEntry(k.CallParams, id)
	if !ok {
		return ""
	}
	return k.CallParams[key]
}

// unwrapCustomInput extracts the freeform input string from a wrapped JSON tool argument object.
func unwrapCustomInput(arguments, param string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(arguments), &obj) == nil && len(obj) > 0 {
		if param != "" {
			if text, ok := obj[param].(string); ok {
				return text
			}
		}
		if len(obj) == 1 {
			for _, value := range obj {
				if text, ok := value.(string); ok {
					return text
				}
			}
		}
	}
	return arguments
}

// readable reports whether an encrypted blob created by made can be read by current.
func readable(made, current string) bool {
	return current == "" || made == "" || made == current
}

// harmonyToken matches reserved OpenAI Harmony tokens that must be escaped for the Codex backend, compiled on first use.
var harmonyToken = lazyRegexp(`<\|(start|end|channel|message|constrain|return|call)\|>`)

const fullwidthBar = "｜"

// neutralize replaces delimiters in Harmony reserved tokens with fullwidth bars, ignoring invisible Unicode format characters.
func neutralize(text string) string {
	if !strings.Contains(text, "<") || !strings.Contains(text, "|") {
		return text
	}
	replace := func(name string) string { return "<" + fullwidthBar + name + fullwidthBar + ">" }
	format := strings.ContainsFunc(text, func(r rune) bool { return r > 0x7f && unicode.Is(unicode.Cf, r) })
	tokens := harmonyToken()
	if !format {
		return tokens.ReplaceAllStringFunc(text, func(m string) string { return replace(tokens.FindStringSubmatch(m)[1]) })
	}
	runes := []rune(text)
	var positions []int
	var visible []rune
	for i, r := range runes {
		if !unicode.Is(unicode.Cf, r) {
			positions = append(positions, i)
			visible = append(visible, r)
		}
	}
	shown := string(visible)
	var out strings.Builder
	cursor := 0
	for _, loc := range tokens.FindAllStringSubmatchIndex(shown, -1) {
		startRune, endRune := len([]rune(shown[:loc[0]])), len([]rune(shown[:loc[1]]))
		start, end := positions[startRune], positions[endRune-1]+1
		out.WriteString(string(runes[cursor:start]))
		out.WriteString(replace(shown[loc[2]:loc[3]]))
		cursor = end
	}
	out.WriteString(string(runes[cursor:]))
	return out.String()
}

// errHarmonyKey is returned when a JSON object key contains a reserved Harmony token.
var errHarmonyKey = errors.New("A request field name contains reserved model tokens and cannot be sanitized.")

// neutralizeAll recursively sanitizes string values in a JSON-compatible structure and rejects keys containing reserved Harmony tokens.
func neutralizeAll(value any) (any, error) {
	switch v := value.(type) {
	case nil, bool, float64, float32, int, int64, int32, json.Number:
		return value, nil
	case string:
		return neutralize(v), nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			n, err := neutralizeAll(item)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if neutralize(k) != k {
				return nil, errHarmonyKey
			}
			n, err := neutralizeAll(item)
			if err != nil {
				return nil, err
			}
			out[k] = n
		}
		return out, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return value, nil
	}
	var plain any
	if json.Unmarshal(raw, &plain) != nil {
		return value, nil
	}
	return neutralizeAll(plain)
}

// imageTypes lists the inline image MIME types accepted by the Responses API.
var imageTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

// errVideo is returned when a message includes video media, which the Responses API does not support.
var errVideo = errors.New("The Responses API does not support video in messages.")

// imagePart converts media into a Responses API content part, rasterizing SVGs to PNG and omitting unsupported formats.
func imagePart(ctx context.Context, media *sessionsv1.Media, role string, rules replayRules) (map[string]any, error) {
	data := media.GetData()
	mime := strings.ToLower(strings.TrimSpace(media.GetMimeType()))
	if mime == "" || mime == "application/octet-stream" {
		mime, _, _ = strings.Cut(http.DetectContentType(data), ";")
		// DetectContentType does not recognize SVG, so check for an <svg root element.
		if strings.HasPrefix(mime, "text/") && bytes.Contains(bytes.ToLower(data[:min(len(data), 1024)]), []byte("<svg")) {
			mime = "image/svg+xml"
		}
	}
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	if role == "assistant" {
		return map[string]any{"type": "output_text", "text": assistantImage}, nil
	}
	if strings.HasPrefix(mime, "video/") {
		return nil, errVideo
	}
	if mime == "image/svg+xml" {
		raster := rules.raster
		if raster == nil {
			raster = transport.Rasterize
		}
		if png, err := raster(ctx, data); err == nil && len(png) > 0 {
			mime, data = "image/png", png
		} else if err != nil {
			log.Debug().Err(err).Msg("Failed to rasterize SVG to PNG, omitting image")
		}
	}
	if !slices.Contains(imageTypes, mime) {
		noun, _, _ := strings.Cut(mime, "/")
		noun = cmp.Or(noun, "file")
		return map[string]any{"type": "input_text", "text": "[" + noun + " omitted: " + mime + " is not a supported " + noun + " format]"}, nil
	}
	return map[string]any{"type": "input_image", "image_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}, nil
}

// messageParts converts a message's text and media into Responses API content parts.
func messageParts(ctx context.Context, m *sessionsv1.Message, role string, rules replayRules) ([]map[string]any, error) {
	kind := "input_text"
	if role == "assistant" {
		kind = "output_text"
	}
	var parts []map[string]any
	if text := m.GetText(); text != "" {
		parts = append(parts, map[string]any{"type": kind, "text": rules.sanitize(text)})
	}
	for _, media := range m.GetMedia() {
		part, err := imagePart(ctx, media, role, rules)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// clampID truncates or hashes a call ID to stay within the 64-character limit.
func clampID(id string) string {
	if utf8.RuneCountInString(id) <= maxItemID {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "call_" + hex.EncodeToString(sum[:])[:32]
}

// fromItemID derives a call_ ID from an fc_ item ID, or returns empty string.
func fromItemID(item string) string {
	if strings.HasPrefix(item, "fc_") && len(item) > 3 {
		return "call_" + item[3:]
	}
	return ""
}

// splitToolID splits a stored tool ID into its call ID and item ID.
func splitToolID(raw string) (string, string) {
	value := strings.TrimSpace(raw)
	if call, item, ok := strings.Cut(value, "|"); ok {
		return strings.TrimSpace(call), strings.TrimSpace(item)
	}
	if strings.HasPrefix(value, "fc_") {
		return "", value
	}
	return value, ""
}

// Tool name shape, disallowed tool name characters and underscore runs, compiled on first use.
var (
	toolNameShape = lazyRegexp(`^[A-Za-z0-9_-]{1,64}$`)
	toolNameChars = lazyRegexp(`[^A-Za-z0-9_-]`)
	underscores   = lazyRegexp(`_+`)
)

// toolName sanitizes a tool name to match the API pattern, returning fallback if empty.
func toolName(name, fallback string) string {
	if toolNameShape().MatchString(name) {
		return name
	}
	coerced := strings.Trim(underscores().ReplaceAllString(toolNameChars().ReplaceAllString(strings.TrimSpace(name), "_"), "_"), "_")
	// Function names are capped at 64 characters by the API.
	coerced = strs.Head(coerced, 64)
	if coerced == "" {
		return fallback
	}
	return coerced
}

// wireIDs assigns unique wire call IDs across duplicate call IDs in a request.
type wireIDs struct {
	seen  map[string]int
	queue map[string][]string
}

func (w *wireIDs) call(id string) string {
	base := clampID(id)
	n := w.seen[base]
	w.seen[base] = n + 1
	wire := base
	if n > 0 {
		wire = clampID(fmt.Sprintf("%s_dup%d", base, n))
	}
	w.queue[base] = append(w.queue[base], wire)
	return wire
}

func (w *wireIDs) output(id string) string {
	base := clampID(id)
	q := w.queue[base]
	if len(q) == 0 {
		return base
	}
	w.queue[base] = q[1:]
	return q[0]
}

// replayRules controls how conversation history and encrypted items are serialized for an endpoint.
type replayRules struct {
	issuer, model string
	// Provider/account identifier for scoping encrypted blobs.
	account string
	// Flags controlling encrypted reasoning replay, item ID preservation, compaction items, and typed content parts.
	encrypted, ids, compaction, typed bool
	// Replays custom_tool_call items as standard function_call items when the endpoint rejects custom tools.
	noCustom bool
	sanitize func(string) string
	// Keep encrypted reasoning only on the newest assistant turn (required by Azure).
	newestOnly bool
	// Encrypted blob digests replayed in this request.
	replayed map[string]bool
	// Encrypted blob digests omitted because they were refused.
	withheld map[string]bool
	// Predicate reporting whether a blob digest was previously refused.
	refused func(digest string) bool
	// Tracks whether the cross-issuer drop warning has been logged.
	warned *atomic.Bool
	// Optional SVG-to-PNG rasterizer (defaults to transport.Rasterize).
	raster func(ctx context.Context, svg []byte) ([]byte, error)
}

// placed pairs an output item with its original output index.
type placed struct {
	at   int
	item map[string]any
}

// status normalizes an item status string to a valid Responses API status.
func status(value string) string {
	s := strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_"), " ", "_")
	switch s {
	case "completed", "incomplete", "in_progress":
		return s
	}
	return "completed"
}

// input converts session messages into Responses API input items along with parallel source message pointers for compaction pruning.
func input(ctx context.Context, messages []*sessionsv1.Message, rules replayRules) ([]any, []*sessionsv1.Message, error) {
	var items []any
	var sources []*sessionsv1.Message
	add := func(m *sessionsv1.Message, entries ...any) {
		items = append(items, entries...)
		source := sourceOf(m, rules)
		for range entries {
			sources = append(sources, source)
		}
	}
	seen := map[string]bool{}
	wire := &wireIDs{seen: map[string]int{}, queue: map[string][]string{}}
	customCalls := map[string]bool{}
	// Finds the latest assistant message with non-compaction reasoning items.
	newest := -1
	if rules.newestOnly {
		for i := len(messages) - 1; i >= 0; i-- {
			reasoning := transport.Carried[carried](messages[i], carrier).Reasoning
			if messages[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT &&
				slices.ContainsFunc(reasoning, func(item map[string]any) bool { return item["type"] != "compaction" }) {
				newest = i
				break
			}
		}
	}
	text := func(role, s string) any {
		if rules.typed {
			kind := "input_text"
			if role == "assistant" {
				kind = "output_text"
			}
			return []map[string]any{{"type": kind, "text": s}}
		}
		return s
	}
	for i, m := range messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_TOOL:
			call, item := splitToolID(m.GetToolCallId())
			call = cmp.Or(call, fromItemID(item))
			if call == "" {
				call = strings.TrimSpace(m.GetToolCallId())
			}
			if call == "" {
				continue
			}
			var output any = rules.sanitize(m.GetText())
			if len(m.GetMedia()) > 0 {
				parts, err := messageParts(ctx, m, "user", rules)
				if err != nil {
					return nil, nil, err
				}
				output = parts
			}
			wireID := wire.output(call)
			itemType := "function_call_output"
			if customCalls[wireID] {
				itemType = "custom_tool_call_output"
			}
			add(m, map[string]any{"type": itemType, "call_id": wireID, "output": output})
		case sessionsv1.Role_ROLE_USER:
			var content any = text("user", rules.sanitize(m.GetText()))
			if len(m.GetMedia()) > 0 {
				parts, err := messageParts(ctx, m, "user", rules)
				if err != nil {
					return nil, nil, err
				}
				content = parts
			}
			add(m, map[string]any{"type": "message", "role": "user", "content": content})
		case sessionsv1.Role_ROLE_ASSISTANT:
			kept := transport.Carried[carried](m, carrier)
			reasoning := kept.Reasoning
			trimmed := false
			if rules.newestOnly && i != newest {
				var checkpoints []map[string]any
				for _, item := range reasoning {
					if item["type"] == "compaction" {
						checkpoints = append(checkpoints, item)
					}
				}
				trimmed = len(checkpoints) != len(reasoning)
				reasoning = checkpoints
			}
			var turn []placed
			if rules.encrypted {
				turn = replayReasoning(reasoning, seen, rules)
			}
			replayed := len(turn)
			messageItems := replayMessages(kept, trimmed, contexts.IsSummary(m), rules)
			turn = append(turn, messageItems...)
			// Synthesizes a fallback assistant message item when no stored message items exist.
			var fallback any
			follower := false
			if len(messageItems) == 0 {
				switch {
				case len(m.GetMedia()) > 0:
					parts, err := messageParts(ctx, m, "assistant", rules)
					if err != nil {
						return nil, nil, err
					}
					fallback = parts
				case strings.TrimSpace(m.GetText()) != "":
					fallback = text("assistant", rules.sanitize(m.GetText()))
				case replayed > 0:
					fallback, follower = text("assistant", " "), true
				}
			}
			start := len(items) + len(turn)
			if fallback != nil {
				start++
			}
			calls := 0
			for _, call := range m.GetToolCalls() {
				if strings.TrimSpace(call.GetName()) == "" {
					continue
				}
				arguments := strings.TrimSpace(call.GetArguments())
				arguments = cmp.Or(arguments, "{}")
				id, _ := splitToolID(call.GetId())
				if id == "" {
					_, item := splitToolID(call.GetId())
					id = fromItemID(item)
				}
				id = cmp.Or(id, transport.CallID(call.GetName(), arguments, start+calls))
				at, ok := kept.callAt(id)
				if !ok {
					at = math.MaxInt
				}
				wireID := wire.call(id)
				var item map[string]any
				if !rules.noCustom && kept.callKind(id) == "custom_tool_call" {
					customCalls[wireID] = true
					rawInput := unwrapCustomInput(arguments, kept.callParam(id))
					item = map[string]any{"type": "custom_tool_call", "call_id": wireID, "name": toolName(call.GetName(), "fn"),
						"input": rules.sanitize(rawInput)}
				} else {
					item = map[string]any{"type": "function_call", "call_id": wireID, "name": toolName(call.GetName(), "fn"),
						"arguments": rules.sanitize(arguments)}
				}
				turn = append(turn, placed{at, item})
				calls++
			}
			slices.SortStableFunc(turn, func(a, b placed) int { return cmp.Compare(a.at, b.at) })
			wired := make([]any, 0, len(turn)+1)
			for _, entry := range turn {
				wired = append(wired, entry.item)
			}
			if fallback != nil && !(follower && calls > 0) {
				item := map[string]any{"type": "message", "role": "assistant", "content": fallback}
				if phase := strings.ToLower(kept.Phase); phase == "commentary" || phase == "final_answer" {
					item["phase"] = phase
				}
				first := slices.IndexFunc(wired, func(entry any) bool {
					kind, _ := entry.(map[string]any)["type"].(string)
					return kind == "function_call" || kind == "custom_tool_call"
				})
				if first < 0 {
					first = len(wired)
				}
				wired = slices.Insert(wired, first, any(item))
			}
			add(m, wired...)
		}
	}
	return items, sources, nil
}

// sourceOf returns m with any summary text sanitized for the endpoint.
func sourceOf(m *sessionsv1.Message, rules replayRules) *sessionsv1.Message {
	if rules.sanitize == nil || !contexts.IsSummary(m) {
		return m
	}
	text := contexts.Text(m)
	clean := rules.sanitize(text)
	if clean == text {
		return m
	}
	copied := contexts.Copy(m)
	copied.Sent = clean
	return copied
}

// replayReasoning filters and formats carried encrypted reasoning and compaction items for replay.
func replayReasoning(reasoning []map[string]any, seen map[string]bool, rules replayRules) []placed {
	var out []placed
	for _, item := range reasoning {
		encrypted, _ := item["encrypted_content"].(string)
		if encrypted == "" {
			continue
		}
		id, _ := item["id"].(string)
		kind, _ := item["type"].(string)
		if id != "" && seen[id] || kind == "compaction" && !rules.compaction {
			continue
		}
		made, _ := item["_issuer_kind"].(string)
		madeModel, _ := item["_issuer_model"].(string)
		// Encrypted blobs are bound to the credential account that created them.
		if account, _ := item[issuerAccount].(string); account != "" && rules.account != "" && account != rules.account {
			continue
		}
		if rules.issuer != "" && made != "" && made != rules.issuer || !readable(madeModel, rules.model) {
			if rules.warned == nil || rules.warned.CompareAndSwap(false, true) {
				log.Warn().Msgf("Dropping reasoning item minted by %s/%s while calling %s/%s because encrypted_content is sealed to its issuer "+
					"and model (model switched mid-session).", made, madeModel, rules.issuer, rules.model)
			}
			continue
		}
		sum := digest(encrypted)
		if rules.refused != nil && rules.refused(sum) {
			if rules.withheld != nil {
				rules.withheld[sum] = true
			}
			continue
		}
		if id != "" {
			seen[id] = true
		}
		if rules.replayed != nil {
			rules.replayed[sum] = true
		}
		at := placeOf(item, -1)
		if kind == "compaction" {
			out = append(out, placed{at, map[string]any{"type": "compaction", "encrypted_content": encrypted}})
			continue
		}
		var summary any = []any{}
		if list, ok := item["summary"].([]any); ok {
			summary = list
		}
		if rules.typed {
			if clean, err := neutralizeAll(summary); err == nil {
				summary = clean
			}
		}
		out = append(out, placed{at, map[string]any{"type": "reasoning", "encrypted_content": encrypted, "summary": summary}})
	}
	return out
}

// stripUnverified returns digests of replayed reasoning blobs with an issuer or model that does not exactly match the current endpoint.
func stripUnverified(messages []*sessionsv1.Message, issuer, model string) map[string]bool {
	dropped := map[string]bool{}
	for _, m := range messages {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		for _, item := range transport.Carried[carried](m, carrier).Reasoning {
			encrypted, _ := item["encrypted_content"].(string)
			if encrypted == "" || item["type"] == "compaction" {
				continue
			}
			made, _ := item["_issuer_kind"].(string)
			madeModel, _ := item["_issuer_model"].(string)
			if made == issuer && madeModel == model {
				continue
			}
			if (made == "" || made == issuer) && readable(madeModel, model) {
				dropped[digest(encrypted)] = true
			}
		}
	}
	return dropped
}

// replayMessages reconstructs carried assistant message items, skipping stale items if a summary was merged without an end marker.
func replayMessages(kept carried, trimmed, summary bool, rules replayRules) []placed {
	if summary && len(kept.Messages) > 0 && !slices.ContainsFunc(kept.Messages, func(raw map[string]any) bool {
		parts, _ := raw["content"].([]any)
		return slices.ContainsFunc(parts, func(p any) bool {
			part, _ := p.(map[string]any)
			text, _ := part["text"].(string)
			return strings.Contains(text, contexts.EndMarker)
		})
	}) {
		return nil
	}
	linked := trimmed
	for _, item := range kept.Reasoning {
		if s, _ := item["encrypted_content"].(string); s != "" {
			linked = true
		}
	}
	var out []placed
	for _, raw := range kept.Messages {
		if raw["type"] != "message" || raw["role"] != "assistant" {
			continue
		}
		var content []map[string]any
		parts, _ := raw["content"].([]any)
		for _, p := range parts {
			part, _ := p.(map[string]any)
			if kind, _ := part["type"].(string); strings.TrimSpace(kind) == "output_text" || strings.TrimSpace(kind) == "text" {
				text, _ := part["text"].(string)
				content = append(content, map[string]any{"type": "output_text", "text": rules.sanitize(text)})
			}
		}
		if len(content) == 0 {
			continue
		}
		item := map[string]any{"type": "message", "role": "assistant", "status": status(fmt.Sprint(raw["status"])), "content": content}
		id, _ := raw["id"].(string)
		id = strings.TrimSpace(id)
		keep := rules.ids && !linked && id != "" && utf8.RuneCountInString(id) <= maxItemID && (rules.issuer != "codex_backend" || strings.HasPrefix(id, "msg"))
		if keep {
			item["id"] = id
		}
		if phase, _ := raw["phase"].(string); strings.TrimSpace(phase) != "" {
			item["phase"] = strings.TrimSpace(phase)
		}
		out = append(out, placed{placeOf(raw, -1), item})
	}
	return out
}

// afterTools reports whether messages end with tool results matching the last assistant message's tool calls.
func afterTools(messages []*sessionsv1.Message) bool {
	trailing := map[string]bool{}
	ids := func(raw string) []string {
		call, item := splitToolID(raw)
		var out []string
		if call != "" {
			out = append(out, call)
		} else if strings.TrimSpace(raw) != "" {
			out = append(out, strings.TrimSpace(raw))
		}
		if canonical := fromItemID(item); canonical != "" {
			out = append(out, canonical)
		}
		return out
	}
	for i := len(messages) - 1; i >= 0; i-- {
		switch messages[i].GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			continue
		case sessionsv1.Role_ROLE_TOOL:
			found := ids(messages[i].GetToolCallId())
			if len(found) == 0 {
				return false
			}
			for _, id := range found {
				trailing[id] = true
			}
			continue
		case sessionsv1.Role_ROLE_ASSISTANT:
			for _, call := range messages[i].GetToolCalls() {
				for _, id := range ids(call.GetId()) {
					if trailing[id] {
						return true
					}
				}
			}
		}
		return false
	}
	return false
}

// Regexes detecting leaked raw tool-call syntax in assistant text, compiled on first use.
var (
	toolCallLeak = lazyRegexp(`(?i)(?:^|[\s>|])to=functions\.[A-Za-z_][\pL\pN_.]*`)
	shellLeak    = lazyRegexp(`(?:^|\n)\s*\{\s*"cmd"\s*:\s*"(?:\\.|[^"\\])*"(?:\s*,\s*"[A-Za-z_][\w-]*"\s*:\s*(?:"(?:\\.|[^"\\])*"|true|false|null|-?\d+(?:\.\d+)?))*\s*\}\s*$`)
	shellLeadIn  = lazyRegexp(`(?i)^(?:(?:next|first|then|okay|ok|alright)\b[\s,—–-]*)?(?:sure,\s*)?(?:now\s+)?(?:let\s+me\s+|i(?:'|')?ll\s+|` +
		`i\s+will\s+|i(?:'|')?m\s+|i\s+am\s+)?(?:creat(?:e|ing)|writ(?:e|ing)|runn?(?:ing)?|execut(?:e|ing)|check(?:ing)?|verif(?:y|ying)|updat(?:e|ing)|` +
		`install(?:ing)?|edit(?:ing)?|mak(?:e|ing))\b`)
)

// leaked reports whether assistant text contains unparsed tool-call syntax.
func leaked(text string) bool {
	if toolCallLeak().MatchString(text) {
		return true
	}
	loc := shellLeak().FindStringIndex(text)
	if loc == nil {
		return false
	}
	lines := strings.FieldsFunc(strings.TrimSpace(text[:loc[0]]), func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\v' || r == '\f' ||
			r == '\x1c' || r == '\x1d' || r == '\x1e' || r == '\u0085' || r == '\u2028' || r == '\u2029'
	})
	return len(lines) > 0 && shellLeadIn().MatchString(strings.TrimSpace(lines[len(lines)-1]))
}

// unfinished reports whether a response or item status is not yet terminal.
func unfinished(status string) bool {
	switch status {
	case "queued", "in_progress", "incomplete":
		return true
	}
	return false
}

// serverCalls reports whether an item type is a server-executed tool call, whose status does not indicate an incomplete turn.
func serverCalls(kind string) bool {
	switch kind {
	case "web_search_call", "file_search_call", "code_interpreter_call", "image_generation_call", "computer_call", "local_shell_call",
		"mcp_call":
		return true
	}
	return false
}

func lower(v any) string {
	s, _ := v.(string)
	return strings.ToLower(strings.TrimSpace(s))
}

// outputParts extracts text and refusal parts from a message item and reports whether any non-empty text is present.
func outputParts(item map[string]any) ([]any, bool) {
	var out []any
	filled := false
	parts, _ := item["content"].([]any)
	for _, p := range parts {
		part, _ := p.(map[string]any)
		field := "text"
		switch part["type"] {
		case "refusal":
			field = "refusal"
		case "output_text", "text":
		default:
			continue
		}
		if text, ok := part[field].(string); ok {
			out = append(out, map[string]any{"type": "output_text", "text": text})
			filled = filled || text != ""
		}
	}
	return out, filled
}

// partsText concatenates and trims text from extracted output parts.
func partsText(parts []any) string {
	var b strings.Builder
	for _, p := range parts {
		part, _ := p.(map[string]any)
		text, _ := part["text"].(string)
		b.WriteString(text)
	}
	return strings.TrimSpace(b.String())
}

// reasoningText extracts text from a reasoning item, preferring its summary.
func reasoningText(item map[string]any) string {
	var chunks []string
	parts, _ := item["summary"].([]any)
	for _, p := range parts {
		part, _ := p.(map[string]any)
		if s, _ := part["text"].(string); s != "" {
			chunks = append(chunks, s)
		}
	}
	if len(chunks) > 0 {
		return strings.TrimSpace(strings.Join(chunks, "\n"))
	}
	s, _ := item["text"].(string)
	return strings.TrimSpace(s)
}

// responseError formats an error message from a response error object or falls back to state.
func responseError(object any, state string) string {
	field := func(name string) string {
		m, _ := object.(map[string]any)
		if s, ok := m[name].(string); ok {
			return strings.TrimSpace(s)
		}
		if v := m[name]; v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	code, message := field("code"), field("message")
	switch {
	case code != "" && message != "":
		return code + ": " + message
	case message != "":
		return message
	case code != "":
		return code
	case object != nil:
		return fmt.Sprint(object)
	}
	return fmt.Sprintf("Provider ended response with status %s.", state)
}

// softFailed represents a response that returned HTTP 2xx with a failed or cancelled status.
type softFailed struct {
	// Error fields extracted from the response error object (or message if non-object).
	body map[string]any
	// Formatted error code/message or status.
	message string
}

func (e *softFailed) Error() string { return e.message }

// softFailure extracts a softFailed error if state is failed or cancelled.
func softFailure(response map[string]any, state string) *softFailed {
	if state != "failed" && state != "cancelled" {
		return nil
	}
	body := map[string]any{}
	switch object := response["error"].(type) {
	case map[string]any:
		for key, value := range object {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				body[key] = text
			}
		}
	default:
		if text := fmt.Sprint(object); truthy(object) && strings.TrimSpace(text) != "" {
			body["message"] = text
		}
	}
	return &softFailed{body: body, message: responseError(response["error"], state)}
}

// classified maps a soft failure to its classified provider error, falling back to an empty-response error when unclassified.
func (e *softFailed) classified(refused transport.Refused) *provider.APIError {
	refusal := &transport.StreamError{Body: map[string]any{"error": e.body}, Text: e.message}
	probe := refused
	probe.Classify = nil
	if failure := probe.Stream(refusal); failure.Reason != provider.ReasonUnknown || failure.Kind != provider.ErrUnknown {
		return refused.Stream(refusal)
	}
	return refused.Empty(e.message, e)
}

// truthy reports whether a JSON value is non-zero and non-empty.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// reply stores normalized output from a Responses object.
type reply struct {
	text, reasoning string
	calls           []*sessionsv1.ToolCall
	kept            carried
	finish          string
	// True if the response stopped due to max_output_tokens.
	exhausted bool
	// Commentary messages emitted while working, also included in reasoning.
	commentary []string
}

// message converts the reply to a sessionsv1.Message and attaches its replay carrier if non-empty.
func (r *reply) message() *sessionsv1.Message {
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: r.text, Reasoning: r.reasoning, ToolCalls: r.calls,
		FinishReason: r.finish, Commentary: r.commentary}
	if !r.kept.empty() {
		if raw, err := json.Marshal(r.kept); err == nil {
			message.Carriers = map[string][]byte{carrier: raw}
		}
	}
	return message
}

// normalize parses a Responses API payload into a reply, validating status, extracting output items, and detecting leaked tool calls when recovering.
func normalize(p *prepared, response map[string]any, issuer, model string, recovering bool) (*reply, error) {
	state := lower(response["status"])
	// Check failed/cancelled status before inspecting output, which is usually empty on failure.
	if soft := softFailure(response, state); soft != nil {
		return nil, soft
	}
	reason := ""
	if details, ok := response["incomplete_details"].(map[string]any); ok {
		reason = lower(details["reason"])
	}
	filtered := state == "incomplete" && reason == "content_filter"
	output, _ := response["output"].([]any)
	if len(output) == 0 {
		outText, _ := response["output_text"].(string)
		switch {
		case strings.TrimSpace(outText) != "":
			output = []any{map[string]any{"type": "message", "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": outText}}}}
		case filtered:
			output = []any{map[string]any{"type": "message", "role": "assistant", "status": "completed", "content": []any{}}}
		default:
			return nil, errors.New("Provider returned an empty response. Try sending your message again.")
		}
	}
	var texts, thoughts, said []string
	var messages, encrypted []map[string]any
	incomplete := unfinished(state)
	streaming := state == "queued" || state == "in_progress"
	commentary, final, reasoned := false, false, false
	out := &reply{exhausted: state == "incomplete" && (reason == "max_output_tokens" || reason == "length")}
	calls := map[string]int{}
	callKinds := map[string]string{}
	callParams := map[string]string{}
	for index, raw := range output {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		kind, _ := item["type"].(string)
		itemState := lower(item["status"])
		if unfinished(itemState) && !serverCalls(kind) {
			incomplete, streaming = true, true
		}
		switch {
		case kind == "message":
			phase := lower(item["phase"])
			isCommentary := phase == "commentary" || phase == "analysis"
			commentary = commentary || isCommentary
			final = final || phase == "final_answer" || phase == "final"
			parts, filled := outputParts(item)
			if !filled {
				continue
			}
			if text := partsText(parts); text != "" && isCommentary {
				thoughts = append(thoughts, text)
				// Analysis stays in reasoning only, while commentary is also surfaced separately.
				if phase == "commentary" {
					said = append(said, text)
				}
			} else if text != "" {
				texts = append(texts, text)
			}
			if phase != "" {
				out.kept.Phase = phase
			}
			entry := map[string]any{"type": "message", "role": "assistant", "status": status(itemState), "content": parts, outputIndex: index}
			if id, _ := item["id"].(string); id != "" {
				entry["id"] = id
			}
			if phase != "" {
				entry["phase"] = phase
			}
			messages = append(messages, entry)
		case kind == "reasoning" || kind == "compaction":
			if kind == "reasoning" {
				reasoned = true
				if text := reasoningText(item); text != "" {
					thoughts = append(thoughts, text)
				}
			}
			if captured := capture(item, kind, issuer, model, accountOf(p.route)); captured != nil {
				captured[outputIndex] = index
				encrypted = append(encrypted, captured)
				if kind == "compaction" {
					log.Info().
						Msgf("Native Responses compaction item captured (%d chars encrypted).", len(captured["encrypted_content"].(string)))
				}
			}
		case (kind == "custom_tool_call" || kind == "function_call") && !unfinished(itemState):
			call := p.toolCall(item, kind, len(out.calls))
			if _, seen := calls[call.GetId()]; !seen {
				calls[call.GetId()] = index
			}
			if kind == "custom_tool_call" {
				callKinds[call.GetId()] = kind
				callParams[call.GetId()] = cmp.Or(p.customParams[call.GetName()], "input")
			}
			out.calls = append(out.calls, call)
		}
	}
	text := strings.TrimSpace(strings.Join(texts, "\n"))
	if outText, _ := response["output_text"].(string); text == "" && (final || !commentary) {
		text = strings.TrimSpace(outText)
	}
	leak := recovering && text != "" && len(out.calls) == 0 && leaked(text)
	if leak {
		log.Warn().Msg("Codex response contains leaked tool-call text in assistant content (no structured function_call items). Treating " +
			"as incomplete so the continuation path can re-elicit a proper tool call. Leaked " +
			"snippet: " + fmt.Sprintf("%q", strs.Head(text, 300)))
		text = ""
	}
	if issuer == "xai_responses" && text == "" && len(out.calls) == 0 && len(thoughts) > 0 {
		joined := strings.Join(thoughts, "\n\n")
		if marker := strings.LastIndex(joined, "<response>"); marker != -1 {
			tail, _, _ := strings.Cut(joined[marker+len("<response>"):], "</response>")
			if salvaged := strings.TrimSpace(tail); salvaged != "" {
				log.Warn().Msgf("xAI response delivered its final answer inside the reasoning channel (<response> delimiter); promoting "+
					"%d chars to assistant content.", len(salvaged))
				text = salvaged
				thoughts = nil
				if prefix := strings.TrimSpace(joined[:marker]); prefix != "" {
					thoughts = []string{prefix}
				}
			}
		}
	}
	out.text = text
	out.reasoning = strings.TrimSpace(strings.Join(thoughts, "\n\n"))
	out.kept.Reasoning = encrypted
	// Omit carried message items and commentary when tool-call syntax leaked into text.
	if !leak {
		out.kept.Messages = messages
		out.commentary = said
	}
	if len(calls) > 0 {
		out.kept.Calls = calls
	}
	if len(callKinds) > 0 {
		out.kept.CallKinds = callKinds
		out.kept.CallParams = callParams
	}
	only := (len(encrypted) > 0 || len(thoughts) > 0 || reasoned) && text == ""
	trusted := state == "completed" && issuer != "codex_backend" && issuer != "xai_responses" && !p.hosted.ResponsesDistrustCompletedStatus
	switch {
	case out.exhausted:
		out.finish = "length"
	case len(out.calls) > 0:
		out.finish = "tool_calls"
	case filtered:
		out.finish = "content_filter"
	case leak || streaming || (incomplete || commentary) && !final || only && !trusted:
		out.finish = "incomplete"
	default:
		out.finish = "stop"
	}
	return out, nil
}

// capture extracts an encrypted reasoning or compaction item stamped with its issuer, model, and account.
func capture(item map[string]any, kind, issuer, model, account string) map[string]any {
	encrypted, _ := item["encrypted_content"].(string)
	if encrypted == "" {
		return nil
	}
	out := map[string]any{"type": kind, "encrypted_content": encrypted}
	if issuer != "" {
		out["_issuer_kind"] = issuer
	}
	if model != "" {
		out["_issuer_model"] = model
	}
	if account != "" {
		out[issuerAccount] = account
	}
	if kind != "reasoning" {
		return out
	}
	id, _ := item["id"].(string)
	if strings.HasPrefix(id, "rs_tmp_") {
		log.Debug().Msg("Skipping transient Codex reasoning item during normalization: " + id)
		return nil
	}
	if id != "" {
		out["id"] = id
	}
	if summary, ok := item["summary"].([]any); ok {
		parts := []any{}
		for _, s := range summary {
			if part, _ := s.(map[string]any); part != nil {
				if text, ok := part["text"].(string); ok {
					parts = append(parts, map[string]any{"type": "summary_text", "text": text})
				}
			}
		}
		out["summary"] = parts
	}
	return out
}

// toolCall converts a Responses output item into a sessionsv1.ToolCall with its original tool name.
// For custom_tool_call items, freeform text input is wrapped as {"<param>": input} for the harness tool.
func (p *prepared) toolCall(item map[string]any, kind string, index int) *sessionsv1.ToolCall {
	name, _ := item["name"].(string)
	if original, ok := p.aliases[name]; ok {
		name = original
	}
	var arguments string
	if kind == "custom_tool_call" {
		rawInput, ok := item["input"].(string)
		if !ok {
			if value, has := item["input"]; has && value != nil {
				raw, _ := json.Marshal(value)
				rawInput = string(raw)
			}
		}
		param := cmp.Or(p.customParams[name], "input")
		encoded, _ := json.Marshal(map[string]any{param: rawInput})
		arguments = string(encoded)
	} else {
		var ok bool
		arguments, ok = item["arguments"].(string)
		if !ok {
			if value, has := item["arguments"]; has {
				raw, _ := json.Marshal(value)
				arguments = string(raw)
			} else {
				arguments = "{}"
			}
		}
	}
	call, _ := item["call_id"].(string)
	raw, _ := item["id"].(string)
	embedded, _ := splitToolID(raw)
	id := strings.TrimSpace(call)
	id = cmp.Or(id, embedded)
	if id == "" {
		id = transport.CallID(name, arguments, index)
	}
	return &sessionsv1.ToolCall{Id: id, Name: name, Arguments: arguments}
}
