package transport

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Forgets every verdict the session earned on replayed encrypted reasoning, on any endpoint and model, as it moved to another route and
// starts there with replay on: the endpoints and models that stopped its replay, refused its own blobs once, or refused a blob of it
func (r *registrant) Moved(session string) {
	prefix := session + "\x00"
	for _, verdicts := range []*sync.Map{&r.replayOff, &r.rejected, &r.refused} {
		verdicts.Range(func(key, _ any) bool {
			if name, ok := key.(string); ok && strings.HasPrefix(name, prefix) {
				verdicts.Delete(key)
			}
			return true
		})
	}
}

// The carrier of the row an unfinished reply's continuation is merged into, from the prior row's and the continuation's own: the
// continuation's items placed after the prior's highest place, its items winning field by field, and the prior's compaction checkpoints
// kept ahead of its reasoning unless it brought a checkpoint of its own, as the earlier reply may hold the only one. Nothing when either
// row keeps no carrier of this wire, which then keeps the one there is
func (r *registrant) Merge(mode provider.APIMode, prior, incoming map[string][]byte) map[string][]byte {
	if mode != provider.ModeCodexResponses || len(prior[carrier]) == 0 || len(incoming[carrier]) == 0 {
		return nil
	}
	var before, after carried
	if !transport.Exact(prior[carrier], &before) || !transport.Exact(incoming[carrier], &after) {
		return nil
	}
	merged := mergeCarried(before, after)
	if merged.empty() {
		return map[string][]byte{carrier: nil}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil
	}
	return map[string][]byte{carrier: raw}
}

// The carrier key of this wire and what drops the blobs named by digest from such a carrier, for blobs the provider refused that the stored
// rows must not replay after a restart. Nothing for another mode or no digest
func (r *registrant) Drop(mode provider.APIMode, digests []string) (string, func(raw []byte) ([]byte, bool)) {
	if mode != provider.ModeCodexResponses || len(digests) == 0 {
		return "", nil
	}
	gone := make(map[string]bool, len(digests))
	for _, sum := range digests {
		gone[sum] = true
	}
	return carrier, func(raw []byte) ([]byte, bool) {
		var kept carried
		if !transport.Exact(raw, &kept) {
			return raw, false
		}
		left := slices.DeleteFunc(slices.Clone(kept.Reasoning), func(item map[string]any) bool {
			blob, _ := item["encrypted_content"].(string)
			return blob != "" && gone[digest(blob)]
		})
		if len(left) == len(kept.Reasoning) {
			return raw, false
		}
		kept.Reasoning = left
		kept.Messages = unlinked(kept.Messages)
		if kept.empty() {
			return nil, true
		}
		out, err := json.Marshal(kept)
		if err != nil {
			return raw, false
		}
		return out, true
	}
}

// Whether a carrier holds nothing a replay sends: no reasoning or compaction item, no message item and no phase. A reply that carried
// nothing keeps no carrier
func (k carried) empty() bool {
	return len(k.Reasoning) == 0 && len(k.Messages) == 0 && k.Phase == ""
}

// The carrier of a row an unfinished reply's continuation is merged into, as Merge describes
func mergeCarried(prior, next carried) carried {
	last := -1
	for _, item := range slices.Concat(prior.Reasoning, prior.Messages) {
		last = max(last, placeOf(item, -1))
	}
	if last >= 0 {
		next.Reasoning = rebased(next.Reasoning, last+1)
		next.Messages = rebased(next.Messages, last+1)
		if len(next.Calls) > 0 {
			calls := make(map[string]int, len(next.Calls))
			for id, at := range next.Calls {
				calls[id] = at + last + 1
			}
			next.Calls = calls
		}
	}
	merged := prior
	if len(next.Reasoning) > 0 {
		merged.Reasoning = next.Reasoning
		checkpoints := slices.DeleteFunc(slices.Clone(prior.Reasoning), func(item map[string]any) bool { return !isCheckpoint(item) })
		if len(checkpoints) > 0 && !slices.ContainsFunc(next.Reasoning, isCheckpoint) {
			merged.Reasoning = append(checkpoints, next.Reasoning...)
		}
	}
	if len(next.Messages) > 0 {
		merged.Messages = next.Messages
	}
	if next.Phase != "" {
		merged.Phase = next.Phase
	}
	if len(next.Calls) > 0 {
		merged.Calls = next.Calls
	}
	return merged
}

// Kept items with each place in their reply's output moved by the offset, an item with no place left as it is
func rebased(items []map[string]any, offset int) []map[string]any {
	if len(items) == 0 {
		return items
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		out[i] = item
		if at := placeOf(item, -1); at >= 0 {
			moved := maps.Clone(item)
			moved[outputIndex] = at + offset
			out[i] = moved
		}
	}
	return out
}

// Message items without their ids, which the provider binds to the reasoning items of their reply: once that reasoning is dropped, an id
// replayed alone is refused
func unlinked(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, len(messages))
	for i, item := range messages {
		out[i] = item
		if _, ok := item["id"]; ok {
			bare := maps.Clone(item)
			delete(bare, "id")
			out[i] = bare
		}
	}
	return out
}
