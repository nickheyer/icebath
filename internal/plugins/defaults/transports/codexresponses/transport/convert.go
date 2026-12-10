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
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a reply carried that is replayed with it: its encrypted reasoning and compaction items stamped with the endpoint and model that
// made them, its message items with their ids, and the phase of its text. Each item and each call, by its call id, keeps its place in the
// reply's output under outputIndex, so a replay sends them in the order the provider gave them
type carried struct {
	Reasoning []map[string]any `json:"reasoning,omitempty"`
	Messages  []map[string]any `json:"messages,omitempty"`
	Phase     string           `json:"phase,omitempty"`
	Calls     map[string]int   `json:"calls,omitempty"`
}

// Field of a kept item that holds its place in the reply's output, left off the wire
const outputIndex = "_codex_output_index"

// Longest id a replayed item may keep
const maxItemID = 64

// Text standing in for an image an assistant turn held, which the API takes no image in
const assistantImage = "[Assistant image omitted during replay]"

// Endpoint that made an encrypted blob: xAI's, the kind's own name for it, the Codex backend, otherwise any other by its route address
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

// Field of a kept blob that names the provider and account whose credential made it, left off the wire
const issuerAccount = "_issuer_account"

// Provider and account whose credential a route's requests go with, by their names in the profile, never the credential itself
func accountOf(route provider.Route) string {
	return route.Provider + "/" + route.Account
}

// Digest a blob is known by once refused, never the blob itself
func digest(blob string) string {
	sum := sha256.Sum256([]byte(blob))
	return hex.EncodeToString(sum[:])
}

// Place a kept item holds in its reply's output, the fallback for one kept with none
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

// Place a call of the reply held in its output: by its call id, or by the id it had before the agent numbered a repeat of it apart
func (k carried) callAt(id string) (int, bool) {
	key, ok := k.callKey(id)
	return k.Calls[key], ok
}

// Key the carrier keeps the place of a call under: its call id, or the id it had before the agent numbered a repeat of it apart
func (k carried) callKey(id string) (string, bool) {
	if _, ok := k.Calls[id]; ok {
		return id, true
	}
	if i := strings.LastIndex(id, "_d"); i > 0 && i+2 < len(id) && strings.Trim(id[i+2:], "0123456789") == "" {
		_, ok := k.Calls[id[:i]]
		return id[:i], ok
	}
	return "", false
}

// Whether a blob can be read: one the model asked made, the only model a blob is sealed to, or one whose model is not known
func readable(made, current string) bool {
	return current == "" || made == "" || made == current
}

// Reserved tokens of OpenAI's Harmony format, which text sent to the Codex backend can't carry as they are
var harmonyToken = regexp.MustCompile(`<\|(start|end|channel|message|constrain|return|call)\|>`)

const fullwidthBar = "｜"

// Text with Harmony's reserved tokens written with fullwidth bars, matched across invisible format characters
func neutralize(text string) string {
	if !strings.Contains(text, "<") || !strings.Contains(text, "|") {
		return text
	}
	replace := func(name string) string { return "<" + fullwidthBar + name + fullwidthBar + ">" }
	format := strings.ContainsFunc(text, func(r rune) bool { return r > 0x7f && unicode.Is(unicode.Cf, r) })
	if !format {
		return harmonyToken.ReplaceAllStringFunc(text, func(m string) string { return replace(harmonyToken.FindStringSubmatch(m)[1]) })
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
	for _, loc := range harmonyToken.FindAllStringSubmatchIndex(shown, -1) {
		startRune, endRune := len([]rune(shown[:loc[0]])), len([]rune(shown[:loc[1]]))
		start, end := positions[startRune], positions[endRune-1]+1
		out.WriteString(string(runes[cursor:start]))
		out.WriteString(replace(shown[loc[2]:loc[3]]))
		cursor = end
	}
	out.WriteString(string(runes[cursor:]))
	return out.String()
}

// Reserved tokens in a key can't be neutralized without changing what the object means
var errHarmonyKey = errors.New("A field name in the request holds words the model reserves, and they can't be made safe without changing the field.")

// Every text of a JSON like value neutralized, an object key that holds a reserved token refused. A value of any other Go shape is read as
// the JSON it is sent as first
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

// Image types the Responses API takes inline: any other, an SVG source among them, fails the whole request
var imageTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

// A message held a video, which the Responses API takes no part of, so the request is not sent
var errVideo = errors.New("The Responses API takes no video in a message.")

// Image part of a picture of a message: an SVG turned to PNG first, a note for a type the API refuses and for an assistant's. A video of
// the user or a tool fails the request rather than going out as words alone
func imagePart(ctx context.Context, media *sessionsv1.Media, role string, rules replayRules) (map[string]any, error) {
	data := media.GetData()
	mime := strings.ToLower(strings.TrimSpace(media.GetMimeType()))
	if mime == "" || mime == "application/octet-stream" {
		mime, _, _ = strings.Cut(http.DetectContentType(data), ";")
		// The sniffer knows no SVG, which is XML whose root element is svg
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
			log.Debug().Err(err).Msg("An SVG picture could not be turned into PNG, so a note goes in its place")
		}
	}
	if !slices.Contains(imageTypes, mime) {
		noun, _, _ := strings.Cut(mime, "/")
		noun = cmp.Or(noun, "file")
		return map[string]any{"type": "input_text", "text": "[" + noun + " omitted: " + mime + " is not a supported " + noun + " format]"}, nil
	}
	return map[string]any{"type": "input_image", "image_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}, nil
}

// Parts of a message with pictures: its text, then its pictures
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

// Call id within the 64 character cap, a hash of a longer one
func clampID(id string) string {
	if utf8.RuneCountInString(id) <= maxItemID {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "call_" + hex.EncodeToString(sum[:])[:32]
}

// Call id of an fc_ item id, empty for any other
func fromItemID(item string) string {
	if strings.HasPrefix(item, "fc_") && len(item) > 3 {
		return "call_" + item[3:]
	}
	return ""
}

// Stored tool id as its call id and its response item id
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

var (
	toolNameShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	toolNameChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	underscores   = regexp.MustCompile(`_+`)
)

// Replayed tool name in the grammar the API takes, the fallback when nothing of it survives
func toolName(name, fallback string) string {
	if toolNameShape.MatchString(name) {
		return name
	}
	coerced := strings.Trim(underscores.ReplaceAllString(toolNameChars.ReplaceAllString(strings.TrimSpace(name), "_"), "_"), "_")
	// A function name is at most 64 characters in the API's grammar, so a longer one is cut there
	coerced = strs.Head(coerced, 64)
	if coerced == "" {
		return fallback
	}
	return coerced
}

// Wire ids of the request's calls, a call id met again numbered so each replayed pair stays apart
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

// How a replay is built for the endpoint
type replayRules struct {
	issuer, model string
	// The provider and account whose credential the request goes with, which a blob made with another credential is never sent to
	account string
	// Encrypted reasoning is replayed, item ids kept, compaction checkpoints kept, text sent as typed parts only
	encrypted, ids, compaction, typed bool
	sanitize                          func(string) string
	// Only the newest assistant turn keeps its encrypted reasoning, as Azure wants
	newestOnly bool
	// Digests of the blobs the request replays, filled as they are put in
	replayed map[string]bool
	// Digests of the blobs left out because the session's model refused them, filled as they are met
	withheld map[string]bool
	// Whether the session's model refused a blob, by its digest, which is then replayed no more
	refused func(digest string) bool
	// The warning about a blob sealed to another endpoint or model was logged, which it is once
	warned *atomic.Bool
	// Turns an SVG picture into PNG, transport.Rasterize when nil
	raster func(ctx context.Context, svg []byte) ([]byte, error)
}

// An input item of a reply with its place in the reply's output
type placed struct {
	at   int
	item map[string]any
}

// Status of a replayed assistant message in the API's vocabulary
func status(value string) string {
	s := strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_"), " ", "_")
	switch s {
	case "completed", "incomplete", "in_progress":
		return s
	}
	return "completed"
}

// Input items of the session's messages: the user's messages, the replies with their encrypted reasoning, message items and calls in the
// order the provider gave them, and the results of the calls. Beside them, parallel, the message each item came from, which a rebuild
// around a compaction checkpoint reads a summary from (sourceOf). errVideo for a video of the user or a tool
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
	// The newest reply with reasoning of its own, not only checkpoints, which replay on every turn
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
			add(m, map[string]any{"type": "function_call_output", "call_id": wire.output(call), "output": output})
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
			// A reply with no message item to replay goes out as its text, or as a follower of the reasoning that has no other item after it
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
				item := map[string]any{"type": "function_call", "call_id": wire.call(id), "name": toolName(call.GetName(), "fn"),
					"arguments": rules.sanitize(arguments)}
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
				first := slices.IndexFunc(wired, func(entry any) bool { return entry.(map[string]any)["type"] == "function_call" })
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

// The message an item of the input came from as the endpoint reads it: a summary with its text as the endpoint takes it, since a rebuild
// around a compaction checkpoint sends a summary again from its message, and any other message as it is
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

// Encrypted reasoning and compaction items of a reply fit to replay with their places in its output: the same endpoint's, of a model that
// can read them, each once, none the session's model refused; their stamps and ids left off as the API wants them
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
		// A blob is provider state sealed to the credential that made it, so one of another account stays with its own
		if account, _ := item[issuerAccount].(string); account != "" && rules.account != "" && account != rules.account {
			continue
		}
		if rules.issuer != "" && made != "" && made != rules.issuer || !readable(madeModel, rules.model) {
			if rules.warned == nil || rules.warned.CompareAndSwap(false, true) {
				log.Warn().Msgf("Dropping reasoning item minted by %s/%s while calling %s/%s, because encrypted_content is sealed to its issuer "+
					"and model. This happens when a session switches model partway through.", made, madeModel, rules.issuer, rules.model)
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

// Digests of the blobs of the messages a request replayed with no exact stamp of its endpoint and model, which a refusal of encrypted
// reasoning drops first: an item stamped with neither or with only one of the two that matches. Compaction checkpoints are never among
// them, and items another endpoint or model made were never replayed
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

// Message items a reply came with, replayed as they were with their places in its output so the prompt cache holds: their ids kept where
// the endpoint takes them, dropped on a turn whose reasoning is replayed with it. A summary merged into the reply rewrote its text, so items
// kept from before the merge, whose parts hold no end marker of the summary, are stale and none is replayed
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

// Whether the messages end on the results of the tool calls the last reply made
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

// Assistant text in content of a reply that should have been a structured tool call
var (
	toolCallLeak = regexp.MustCompile(`(?i)(?:^|[\s>|])to=functions\.[A-Za-z_][\pL\pN_.]*`)
	shellLeak    = regexp.MustCompile(`(?:^|\n)\s*\{\s*"cmd"\s*:\s*"(?:\\.|[^"\\])*"(?:\s*,\s*"[A-Za-z_][\w-]*"\s*:\s*(?:"(?:\\.|[^"\\])*"|true|false|null|-?\d+(?:\.\d+)?))*\s*\}\s*$`)
	shellLeadIn  = regexp.MustCompile(`(?i)^(?:(?:next|first|then|okay|ok|alright)\b[\s,—–-]*)?(?:sure,\s*)?(?:now\s+)?(?:let\s+me\s+|i(?:'|')?ll\s+|` +
		`i\s+will\s+|i(?:'|')?m\s+|i\s+am\s+)?(?:creat(?:e|ing)|writ(?:e|ing)|runn?(?:ing)?|execut(?:e|ing)|check(?:ing)?|verif(?:y|ying)|updat(?:e|ing)|` +
		`install(?:ing)?|edit(?:ing)?|mak(?:e|ing))\b`)
)

// Whether reply text carries a tool call the model didn't make as one
func leaked(text string) bool {
	if toolCallLeak.MatchString(text) {
		return true
	}
	loc := shellLeak.FindStringIndex(text)
	if loc == nil {
		return false
	}
	lines := strings.FieldsFunc(strings.TrimSpace(text[:loc[0]]), func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\v' || r == '\f' ||
			r == '\x1c' || r == '\x1d' || r == '\x1e' || r == '\u0085' || r == '\u2028' || r == '\u2029'
	})
	return len(lines) > 0 && shellLeadIn.MatchString(strings.TrimSpace(lines[len(lines)-1]))
}

// Statuses of a response or item that isn't finished
var unfinished = map[string]bool{"queued": true, "in_progress": true, "incomplete": true}

// Call items the provider's server makes itself, whose status says nothing of the reply
var serverCalls = map[string]bool{"web_search_call": true, "file_search_call": true, "code_interpreter_call": true, "image_generation_call": true,
	"computer_call": true, "local_shell_call": true, "mcp_call": true}

func lower(v any) string {
	s, _ := v.(string)
	return strings.ToLower(strings.TrimSpace(s))
}

// Parts of a message item as it is kept to replay, each text exactly as it came and a refusal's words as text, and whether any part holds
// text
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

// Text of the kept parts of a message item, joined and trimmed as it is shown
func partsText(parts []any) string {
	var b strings.Builder
	for _, p := range parts {
		part, _ := p.(map[string]any)
		text, _ := part["text"].(string)
		b.WriteString(text)
	}
	return strings.TrimSpace(b.String())
}

// Text of a reasoning item, its summary first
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

// Message of an error object of a response, by its code and message, otherwise its status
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
	return fmt.Sprintf("The provider ended the reply with the state %s.", state)
}

// A Responses object the provider ended failed or cancelled with a success status, whose error object says why as an error body would
type softFailed struct {
	// The fields of the error object that hold text, or its text as the message when it is no object
	body map[string]any
	// The code and message of the error object, otherwise the state, as the user reads them
	message string
}

func (e *softFailed) Error() string { return e.message }

// Failure of a Responses object whose state is failed or cancelled, nil for any other state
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

// Error of a failed or cancelled Responses object, read as the error body its error object is: one that a rate limit, a spent quota, a
// refused sign-in or a context over the model's window explains is that refusal, which another credential or a smaller context answers.
// Any other is the reply that came back empty, its code kept in its words, which the request is asked again for. The request's own reading
// of refusals receives only the error returned
func (e *softFailed) classified(refused transport.Refused) *provider.APIError {
	refusal := &transport.StreamError{Body: map[string]any{"error": e.body}, Text: e.message}
	probe := refused
	probe.Classify = nil
	switch failure := probe.Stream(refusal); {
	case failure.Kind == provider.ErrRateLimit, failure.Kind == provider.ErrQuota, failure.Kind == provider.ErrAuth, failure.Reason.Pressure():
		return refused.Stream(refusal)
	}
	return refused.Empty(e.message, e)
}

// Whether a JSON value counts as given: not null, false, zero, nor an empty text, list or object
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

// Reply of a Responses object
type reply struct {
	text, reasoning string
	calls           []*sessionsv1.ToolCall
	kept            carried
	finish          string
	// The provider ended it unfinished because it ran out of output tokens
	exhausted bool
	// Text of each message the model wrote while it worked, in the order given, which its reasoning holds as well
	commentary []string
}

// The agent message of a reply: its text, reasoning, calls and finish, the notes the model wrote while it worked, and the carrier of what
// it replays when it carried any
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

// Reply of a Responses object: its text, its reasoning and commentary, its calls under the names the agent knows, the items replayed with
// it stamped with the endpoint and model that made them and their places in the output, and its finish: incomplete when it isn't done,
// holds only reasoning from an endpoint whose completed status isn't trusted, or leaked a tool call into its text. Only a reply recovering
// leaks reads tool call text as a call the model failed to make; a helper's reply keeps such text as its answer
func normalize(p *prepared, response map[string]any, issuer, model string, recovering bool) (*reply, error) {
	state := lower(response["status"])
	// A failed or cancelled response usually has no output, so its state is read before its output, which would hide its error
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
			return nil, errors.New("The provider sent back a reply with nothing in it. Send your message again.")
		}
	}
	var texts, thoughts, said []string
	var messages, encrypted []map[string]any
	incomplete := unfinished[state]
	streaming := state == "queued" || state == "in_progress"
	commentary, final, reasoned := false, false, false
	out := &reply{exhausted: state == "incomplete" && (reason == "max_output_tokens" || reason == "length")}
	calls := map[string]int{}
	for index, raw := range output {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		kind, _ := item["type"].(string)
		itemState := lower(item["status"])
		if unfinished[itemState] && !serverCalls[kind] {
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
				// Analysis is the model's scratchpad, which stays reasoning alone; commentary is a note shown apart where the profile says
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
		case kind == "custom_tool_call" || kind == "function_call" && !unfinished[itemState]:
			call := p.toolCall(item, kind, len(out.calls))
			if _, seen := calls[call.GetId()]; !seen {
				calls[call.GetId()] = index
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
	// A reply whose text leaked a tool call keeps no message item, and so no note apart, as none of it is replayed as written
	if !leak {
		out.kept.Messages = messages
		out.commentary = said
	}
	if len(calls) > 0 {
		out.kept.Calls = calls
	}
	only := (len(encrypted) > 0 || len(thoughts) > 0 || reasoned) && text == ""
	trusted := state == "completed" && issuer != "codex_backend" && issuer != "xai_responses" && !p.hosted.ResponsesDistrustCompletedStatus
	switch {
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

// Reasoning or compaction item kept to replay, stamped with the endpoint and model that made it. nil for one without a blob, and for a
// transient reasoning item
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

// Tool call of an output item, its id the call id it came with, its name the one the agent knows
func (p *prepared) toolCall(item map[string]any, kind string, index int) *sessionsv1.ToolCall {
	name, _ := item["name"].(string)
	key := "input"
	if kind == "function_call" {
		key = "arguments"
	}
	arguments, ok := item[key].(string)
	if !ok {
		if value, has := item[key]; has {
			raw, _ := json.Marshal(value)
			arguments = string(raw)
		} else {
			arguments = "{}"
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
	if original, ok := p.aliases[name]; ok {
		name = original
	}
	return &sessionsv1.ToolCall{Id: id, Name: name, Arguments: arguments}
}
