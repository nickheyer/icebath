package transport

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// retainedUsers and retainedSummaries set the approximate token budgets for user messages and summaries retained from before the latest compaction checkpoint.
const (
	retainedUsers     = 64000
	retainedSummaries = 32000
	// charsPerToken is the approximate character-to-token ratio used for truncation bounds.
	charsPerToken = 4
)

// cutMark indicates that a user message was truncated to fit the context budget.
const cutMark = "\n\n[The rest of this message was cut to fit the context.]"

// pruneCheckpointed rebuilds the input around the last compaction checkpoint, retaining that checkpoint run, recent pre-checkpoint user messages and summaries within their token budgets (plus pre-checkpoint function_call items answered after the checkpoint), and all post-checkpoint items.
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
		if item, ok := entry.(map[string]any); ok && (item["type"] == "function_call_output" || item["type"] == "custom_tool_call_output") {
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
		if id, _ := entry["call_id"].(string); (entry["type"] == "function_call" || entry["type"] == "custom_tool_call") && answered[id] {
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
		// Stop retaining older user messages once a message cannot be truncated, preserving chronological order.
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

// retainedSummary formats a summary message as a typed-part message item matching its original role.
func retainedSummary(source *sessionsv1.Message, text string) map[string]any {
	role, kind := "assistant", "output_text"
	if source.GetRole() == sessionsv1.Role_ROLE_USER {
		role, kind = "user", "input_text"
	}
	return map[string]any{"type": "message", "role": role, "content": []map[string]any{{"type": kind, "text": text}}}
}

// roughTokens estimates the token count for text, returning at least 1.
func roughTokens(text string) int {
	return max(1, contexts.EstimateText(text))
}

// headWithin returns the longest prefix of text with an estimated token count within budget.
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

// cutParts truncates a list of typed content parts to fit within budget, appending cutMark if space permits.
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

// partCost estimates the token cost of a typed content part.
func partCost(part map[string]any, image int) int {
	if part["type"] == "input_image" {
		return max(1, image)
	}
	text, _ := part["text"].(string)
	return roughTokens(text)
}

// pictures counts input_image parts in content.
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

// partList extracts a slice of parts from content if it is a slice.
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

// itemText extracts and joins non-empty text fields from content, returning false if none exist.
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

// holdsImage reports whether content contains an input_image part with a non-empty image_url.
func holdsImage(content any) bool {
	list, _ := partList(content)
	return slices.ContainsFunc(list, func(p any) bool {
		part, _ := p.(map[string]any)
		kind, _ := part["type"].(string)
		address, _ := part["image_url"].(string)
		return strings.ToLower(strings.TrimSpace(kind)) == "input_image" && strings.TrimSpace(address) != ""
	})
}

// typedParts returns content as a slice of maps if every element is a valid input_text or input_image part.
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

// checkpoint reports whether an input entry is a compaction checkpoint item.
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

// isCheckpoint reports whether item is a compaction item with non-empty encrypted_content.
func isCheckpoint(item map[string]any) bool {
	blob, _ := item["encrypted_content"].(string)
	return item["type"] == "compaction" && strings.TrimSpace(blob) != ""
}

// Checkpointed reports whether the carrier under key belongs to this transport and contains a compaction checkpoint.
func (r *registrant) Checkpointed(key string, raw []byte) bool {
	if key != carrier {
		return false
	}
	var kept carried
	return transport.Exact(raw, &kept) && slices.ContainsFunc(kept.Reasoning, isCheckpoint)
}

// Shed removes compaction checkpoints from raw that share the same issuer kind, model, and account as checkpoints in newer.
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

// stampOf returns the issuer kind, model, and account from a carried item.
func stampOf(item map[string]any) [3]string {
	kind, _ := item["_issuer_kind"].(string)
	model, _ := item["_issuer_model"].(string)
	account, _ := item[issuerAccount].(string)
	return [3]string{kind, model, account}
}
