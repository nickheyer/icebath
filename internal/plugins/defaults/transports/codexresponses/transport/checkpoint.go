package transport

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// retainedUsers and retainedSummaries are the budgets, in rough tokens, for the user's messages and the summaries before the newest
// compaction checkpoint that are sent after it. The oldest user message that only partly fits is cut and ends with cutMark.
const (
	retainedUsers     = 64000
	retainedSummaries = 32000
	// Characters a token holds at most in the rough estimate, so a head of budget times this many characters is never short of the budget
	charsPerToken = 4
)

// cutMark tells the model that the rest of a user message was left out to fit the budget
const cutMark = "\n\n[The rest of this message was cut to fit the context.]"

// Input built around the newest compaction checkpoint the provider handed back, as the provider renders nothing placed before one: the
// newest run of checkpoints, then the newest user messages and summaries from before them within their budgets, oldest first, then
// everything after. sources holds the message each item came from, parallel to the input, or nil: a summary is read from its message,
// which its item may not show any more, and is sent as a message of its own whole or not at all, once for each text. A user message is
// kept whole when it fits, its head when only that does, and an older one never takes the place of one that can't be cut; a user message
// with no text is kept only for a picture it holds, each picture costing image tokens, the route's price of one. A call made before the
// checkpoints whose result comes after them stays, so the result is never sent without its call. The input as it is when it holds no
// checkpoint
func pruneCheckpointed(input []any, sources []*sessionsv1.Message, image int) []any {
	last := -1
	for i, entry := range input {
		if checkpoint(entry) {
			last = i
		}
	}
	if last < 0 {
		return input
	}
	start := last
	for start > 0 && checkpoint(input[start-1]) {
		start--
	}
	if len(sources) != len(input) {
		sources = nil
	}
	answered := map[string]bool{}
	for _, entry := range input[last+1:] {
		if item, ok := entry.(map[string]any); ok && item["type"] == "function_call_output" {
			if id, _ := item["call_id"].(string); id != "" {
				answered[id] = true
			}
		}
	}
	users, summaries := retainedUsers, retainedSummaries
	var kept []any
	seen := map[string]bool{}
	summary := func(text string, entry any) {
		if strings.TrimSpace(text) == "" || summaries <= 0 || seen[text] {
			return
		}
		if cost := roughTokens(text); cost <= summaries {
			seen[text] = true
			kept = append(kept, entry)
			summaries -= cost
		}
	}
	for i := start - 1; i >= 0; i-- {
		entry, ok := input[i].(map[string]any)
		if !ok {
			continue
		}
		if id, _ := entry["call_id"].(string); entry["type"] == "function_call" && answered[id] {
			kept = append(kept, entry)
		}
		if sources != nil && contexts.IsSummary(sources[i]) {
			text := contexts.Text(sources[i])
			summary(text, retainedSummary(sources[i], text))
			continue
		}
		if kind, typed := entry["type"]; typed && kind != "message" {
			continue
		}
		content := entry["content"]
		measured := content
		if _, has := entry["output_text"]; measured == nil && has {
			measured = entry["output_text"]
		}
		text, has := itemText(measured)
		summarized := has && contexts.Classify(text) != ""
		user := entry["role"] == "user"
		switch {
		case !user && !summarized:
			continue
		case !has && !(user && holdsImage(content)):
			continue
		case summarized:
			summary(text, entry)
			continue
		case users <= 0:
			continue
		}
		parts, typed := typedParts(content)
		cost := max(1, contexts.EstimateText(text)+pictures(content)*max(image, 0))
		if typed {
			cost = 0
			for _, part := range parts {
				cost += partCost(part, image)
			}
		}
		if cost <= users {
			kept = append(kept, entry)
			users -= cost
			continue
		}
		var head any
		switch whole := content.(type) {
		case string:
			room, mark := users-roughTokens(cutMark), cutMark
			if room <= 0 {
				room, mark = users, ""
			}
			if cut := headWithin(whole, room); strings.TrimSpace(cut) != "" {
				head = cut + mark
			}
		default:
			if typed {
				if cut := cutParts(parts, users, image); len(cut) > 0 {
					head = cut
				}
			}
		}
		if head != nil {
			trimmed := maps.Clone(entry)
			trimmed["content"] = head
			kept = append(kept, trimmed)
		}
		// A message that can't be cut ends the user messages kept, so an older ask never stands in for a newer one
		users = 0
	}
	out := make([]any, 0, len(input))
	out = append(out, input[start:last+1]...)
	for i := len(kept) - 1; i >= 0; i-- {
		out = append(out, kept[i])
	}
	out = append(out, input[last+1:]...)
	log.Debug().
		Msgf("Pruned pre-checkpoint items: %d input -> %d retained (user_rem=%d, summary_rem=%d)", len(input), len(out), users, summaries)
	return out
}

// Message a summary is sent as after the checkpoints, from the message it came from: in the user's voice when that message was the
// user's, otherwise in the model's, its text as typed parts every endpoint takes
func retainedSummary(source *sessionsv1.Message, text string) map[string]any {
	role, kind := "assistant", "output_text"
	if source.GetRole() == sessionsv1.Role_ROLE_USER {
		role, kind = "user", "input_text"
	}
	return map[string]any{"type": "message", "role": role, "content": []map[string]any{{"type": kind, "text": text}}}
}

// Rough tokens a text kept after the checkpoints costs, never 0 so an item with no text still takes budget
func roughTokens(text string) int {
	return max(1, contexts.EstimateText(text))
}

// Longest head of a text whose rough tokens fit the budget. A text of plain ASCII gets budget times charsPerToken characters, which cost
// exactly the budget; any other is searched for, so a script of more tokens to the character is not kept past the budget
func headWithin(text string, budget int) string {
	runes := []rune(text)
	head := runes[:min(len(runes), max(budget, 0)*charsPerToken)]
	if !slices.ContainsFunc(head, func(r rune) bool { return r > unicode.MaxASCII }) {
		return string(head)
	}
	lo, hi := 0, len(head)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if roughTokens(string(runes[:mid])) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(runes[:lo])
}

// Head of typed parts within the budget, each part kept with its other fields: the parts that fit whole, then the head of the text part
// that doesn't, a picture that doesn't fit ending it whole, then a text part of cutMark when the budget holds it as well. Nothing when no
// part keeps any text or picture
func cutParts(parts []map[string]any, budget, image int) []any {
	mark := strings.TrimLeft(cutMark, "\n")
	room := budget - roughTokens(mark)
	if room <= 0 {
		room, mark = budget, ""
	}
	var head []any
	for _, part := range parts {
		cost := partCost(part, image)
		if cost <= room {
			head = append(head, part)
			room -= cost
			continue
		}
		if text, ok := part["text"].(string); ok && part["type"] == "input_text" {
			if kept := headWithin(text, room); kept != "" {
				cut := maps.Clone(part)
				cut["text"] = kept
				head = append(head, cut)
			}
		}
		break
	}
	if !slices.ContainsFunc(head, func(p any) bool {
		part := p.(map[string]any)
		text, _ := part["text"].(string)
		return part["type"] == "input_image" || strings.TrimSpace(text) != ""
	}) {
		return nil
	}
	if mark != "" {
		head = append(head, map[string]any{"type": "input_text", "text": mark})
	}
	return head
}

// Rough tokens a typed part kept after the checkpoints costs: a text part its text, a picture the route's price of one, never 0
func partCost(part map[string]any, image int) int {
	if part["type"] == "input_image" {
		return max(1, image)
	}
	text, _ := part["text"].(string)
	return roughTokens(text)
}

// Pictures a content holds as the converter writes them
func pictures(content any) int {
	list, _ := partList(content)
	n := 0
	for _, p := range list {
		if holdsImage([]any{p}) {
			n++
		}
	}
	return n
}

// Parts of a list content, read as JSON gives them, and whether the content is a list
func partList(content any) ([]any, bool) {
	switch c := content.(type) {
	case []any:
		return c, true
	case []map[string]any:
		out := make([]any, len(c))
		for i, part := range c {
			out[i] = part
		}
		return out, true
	}
	return nil, false
}

// Text of an item's content to measure: a string that is not blank, or the texts of its parts, each part's text, input_text or output_text
// and the text of its metadata, trimmed and joined by spaces. False when it holds none
func itemText(content any) (string, bool) {
	if s, ok := content.(string); ok {
		return s, strings.TrimSpace(s) != ""
	}
	list, ok := partList(content)
	if !ok {
		return "", false
	}
	var texts []string
	for _, p := range list {
		candidates := []any{p}
		if part, ok := p.(map[string]any); ok {
			var first any
			for _, key := range []string{"text", "input_text", "output_text"} {
				if truthy(part[key]) {
					first = part[key]
					break
				}
			}
			candidates = []any{first}
			if meta, ok := part["metadata"].(map[string]any); ok {
				candidates = append(candidates, meta["text"])
			}
		}
		for _, candidate := range candidates {
			if s, ok := candidate.(string); ok && strings.TrimSpace(s) != "" {
				texts = append(texts, strings.TrimSpace(s))
			}
		}
	}
	text := strings.Join(texts, " ")
	return text, strings.TrimSpace(text) != ""
}

// Whether a content holds a picture as the converter writes one: an input_image part with an address
func holdsImage(content any) bool {
	list, _ := partList(content)
	return slices.ContainsFunc(list, func(p any) bool {
		part, _ := p.(map[string]any)
		kind, _ := part["type"].(string)
		address, _ := part["image_url"].(string)
		return strings.ToLower(strings.TrimSpace(kind)) == "input_image" && strings.TrimSpace(address) != ""
	})
}

// Parts of a content that is only typed input_text parts, each with a text, and pictures as the converter writes them, and whether it is:
// the one list shape whose head can be cut part by part
func typedParts(content any) ([]map[string]any, bool) {
	list, _ := partList(content)
	if len(list) == 0 {
		return nil, false
	}
	parts := make([]map[string]any, len(list))
	for i, p := range list {
		part, _ := p.(map[string]any)
		if _, text := part["text"].(string); !(part["type"] == "input_text" && text) && !(part["type"] == "input_image" && holdsImage([]any{p})) {
			return nil, false
		}
		parts[i] = part
	}
	return parts, true
}

// Whether an input entry is a compaction checkpoint the provider rebuilds the context from
func checkpoint(entry any) bool {
	switch e := entry.(type) {
	case json.RawMessage:
		var probe struct {
			Type      string `json:"type"`
			Encrypted string `json:"encrypted_content"`
		}
		return json.Unmarshal(e, &probe) == nil && isCheckpoint(map[string]any{"type": probe.Type, "encrypted_content": probe.Encrypted})
	case map[string]any:
		return isCheckpoint(e)
	}
	return false
}

// Whether a kept item is a checkpoint of the provider's own compaction: a compaction item that holds a blob to replay
func isCheckpoint(item map[string]any) bool {
	blob, _ := item["encrypted_content"].(string)
	return item["type"] == "compaction" && strings.TrimSpace(blob) != ""
}

// Whether the carrier a reply keeps under the key is this transport's and holds a checkpoint. Only the newest checkpoint run is replayed
// (pruneCheckpointed), so a reply that keeps one makes the checkpoints of every older reply dead weight in the stored rows
func (r *registrant) Checkpointed(key string, raw []byte) bool {
	if key != carrier {
		return false
	}
	var kept carried
	return transport.Exact(raw, &kept) && slices.ContainsFunc(kept.Reasoning, isCheckpoint)
}

// The carrier a reply keeps under the key without the checkpoints the newer carrier shadows, those made by the endpoint, model and account
// of one the newer carrier holds, its other reasoning items, message items and phase kept, and whether it held any. A checkpoint of
// another route or account stays: it is the one that route replays. nil when nothing is left. A carrier of another key, or one that can't
// be read, comes back as it was (upstream _drop_shadowed_checkpoint_rows)
func (r *registrant) Shed(key string, newer, raw []byte) ([]byte, bool) {
	var fresh, kept carried
	if key != carrier || !transport.Exact(newer, &fresh) || !transport.Exact(raw, &kept) {
		return raw, false
	}
	stamps := map[[3]string]bool{}
	for _, item := range fresh.Reasoning {
		if isCheckpoint(item) {
			stamps[stampOf(item)] = true
		}
	}
	shadowed := func(item map[string]any) bool { return isCheckpoint(item) && stamps[stampOf(item)] }
	if !slices.ContainsFunc(kept.Reasoning, shadowed) {
		return raw, false
	}
	kept.Reasoning = slices.DeleteFunc(kept.Reasoning, shadowed)
	if kept.empty() {
		return nil, true
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw, false
	}
	return out, true
}

// Endpoint, model and account a kept blob was made by
func stampOf(item map[string]any) [3]string {
	kind, _ := item["_issuer_kind"].(string)
	model, _ := item["_issuer_model"].(string)
	account, _ := item[issuerAccount].(string)
	return [3]string{kind, model, account}
}
