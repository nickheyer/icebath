package transport

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// retainedUsers and retainedSummaries are the model's context budgets, in tokens, for the user's messages and the summaries before the
// newest compaction checkpoint that are sent after it. The oldest user message that only partly fits is cut and ends with cutMark.
const (
	retainedUsers     = 64000
	retainedSummaries = 32000
	charsPerToken     = 4
)

// Start of a summary icebath left in the session's messages when it compacted them itself
const summaryStart = "[CONTEXT COMPACTION"

// cutMark tells the model that the rest of a user message was left out to fit the budget
const cutMark = "\n\n[The rest of this message was cut to fit the context.]"

// Input built around the newest compaction checkpoint the provider handed back: the checkpoints, then the newest messages of the user and
// summaries from before them within their budgets, then everything after. The input as it is when it holds no checkpoint
func pruneCheckpointed(input []any) []any {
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
	users, summaries := retainedUsers, retainedSummaries
	var kept []any
	seen := map[string]bool{}
	for i := start - 1; i >= 0; i-- {
		entry, ok := input[i].(map[string]any)
		if !ok {
			continue
		}
		role, _ := entry["role"].(string)
		text := entryText(entry["content"])
		switch {
		case strings.HasPrefix(strings.TrimSpace(text), summaryStart):
			cost := max(1, utf8.RuneCountInString(text)/charsPerToken)
			if summaries > 0 && cost <= summaries && !seen[text] {
				seen[text] = true
				kept = append(kept, entry)
				summaries -= cost
			}
		case role == "user" && users > 0:
			cost := max(1, utf8.RuneCountInString(text)/charsPerToken)
			if cost <= users {
				kept = append(kept, entry)
				users -= cost
				continue
			}
			if head := strs.Head(text, users*charsPerToken); strings.TrimSpace(head) != "" {
				kept = append(kept, map[string]any{"role": "user", "content": []map[string]any{{"type": "input_text", "text": head + cutMark}}})
			}
			users = 0
		}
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

// Whether an input entry is a compaction checkpoint
func checkpoint(entry any) bool {
	switch e := entry.(type) {
	case json.RawMessage:
		var probe struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(e, &probe) == nil && probe.Type == "compaction"
	case map[string]any:
		return isCheckpoint(e)
	}
	return false
}

// Whether a kept item is a checkpoint of the provider's own compaction
func isCheckpoint(item map[string]any) bool {
	return item["type"] == "compaction"
}

// Whether the carrier a reply keeps under the key is this transport's and holds a checkpoint. Only the newest checkpoint run is replayed
// (pruneCheckpointed), so a reply that keeps one makes the checkpoints of every older reply dead weight in the stored rows
func (r *registrant) Checkpointed(key string, raw []byte) bool {
	if key != carrier {
		return false
	}
	var kept carried
	return json.Unmarshal(raw, &kept) == nil && slices.ContainsFunc(kept.Reasoning, isCheckpoint)
}

// The carrier a reply keeps under the key without its checkpoints, its other reasoning items, message items and phase kept, and whether
// it held any. nil when nothing is left, as a reply that carried nothing keeps no carrier. A carrier of another key, or one that can't be
// read, comes back as it was (upstream _drop_shadowed_checkpoint_rows)
func (r *registrant) Shed(key string, raw []byte) ([]byte, bool) {
	var kept carried
	if key != carrier || json.Unmarshal(raw, &kept) != nil || !slices.ContainsFunc(kept.Reasoning, isCheckpoint) {
		return raw, false
	}
	kept.Reasoning = slices.DeleteFunc(kept.Reasoning, isCheckpoint)
	if len(kept.Reasoning) == 0 && len(kept.Messages) == 0 && kept.Phase == "" {
		return nil, true
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw, false
	}
	return out, true
}

// Text of an entry's content, its text parts joined
func entryText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []map[string]any:
		var parts []string
		for _, part := range c {
			if text, ok := part["text"].(string); ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
