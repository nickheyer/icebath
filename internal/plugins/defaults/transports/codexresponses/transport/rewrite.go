package transport

import (
	"cmp"
	"encoding/json"
	"maps"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rewrite updates stored call output indices when tool calls are split into child calls or dropped before saving.
func (r *registrant) Rewrite(raw []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte {
	var kept carried
	if json.Unmarshal(raw, &kept) != nil || len(kept.Calls) == 0 {
		return raw
	}
	calls := maps.Clone(kept.Calls)
	assigned := map[string]bool{}
	changed := false
	for parent, children := range split {
		key, ok := kept.callKey(placeKey(parent))
		if !ok {
			continue
		}
		at := kept.Calls[key]
		delete(calls, key)
		changed = true
		for _, child := range children {
			id := placeKey(child.GetId())
			if id == "" || dropped[child.GetId()] || dropped[id] {
				continue
			}
			calls[id], assigned[id] = at, true
		}
	}
	for id := range dropped {
		key, ok := kept.callKey(placeKey(id))
		if _, held := calls[key]; !ok || !held || assigned[key] {
			continue
		}
		delete(calls, key)
		changed = true
	}
	if !changed {
		return raw
	}
	kept.Calls = calls
	if len(calls) == 0 {
		kept.Calls = nil
	}
	if kept.empty() {
		return nil
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	return out
}

// placeKey returns the call ID used to index a tool call's output position.
func placeKey(raw string) string {
	id, item := splitToolID(raw)
	return cmp.Or(id, fromItemID(item))
}
