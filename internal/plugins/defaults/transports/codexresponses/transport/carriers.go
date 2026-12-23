package transport

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Moved clears all cached encrypted reasoning replay verdicts for session when it switches routes.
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

// Merge combines the transport carriers from a prior unfinished reply and its continuation, rebasing output indices and retaining prior compaction checkpoints when the continuation omits them.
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

// Drop returns the carrier key and a transform that removes refused encrypted reasoning blobs matching digests, unlinking message IDs if any reasoning items were removed.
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

// empty reports whether the carrier has no reasoning items, message items, phase, or custom call kinds to replay.
func (k carried) empty() bool {
	return len(k.Reasoning) == 0 && len(k.Messages) == 0 && k.Phase == "" && len(k.CallKinds) == 0
}

// mergeCarried merges a prior carrier with a continuation carrier, rebasing output indices.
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
	if len(next.CallKinds) > 0 {
		kinds := maps.Clone(merged.CallKinds)
		if kinds == nil {
			kinds = map[string]string{}
		}
		maps.Copy(kinds, next.CallKinds)
		merged.CallKinds = kinds
	}
	if len(next.CallParams) > 0 {
		params := maps.Clone(merged.CallParams)
		if params == nil {
			params = map[string]string{}
		}
		maps.Copy(params, next.CallParams)
		merged.CallParams = params
	}
	return merged
}

// rebased shifts each item's output index by offset, leaving unindexed items unchanged.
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

// unlinked strips item IDs from messages because the provider rejects orphaned message IDs once their paired reasoning items are dropped.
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
