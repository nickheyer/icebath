package transport

import (
	"cmp"
	"encoding/json"
	"maps"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The carrier of a reply whose calls the agent split or dropped before it stored the reply: each call split, by the id it had, gives its
// place in the reply's output to every child it kept, so the children replay where the call stood, in their order, and each call dropped
// loses its place, every other place and item kept. The carrier as given when it places none of those calls or can't be read, nil when
// nothing a replay sends is left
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

// Id a call's place in its reply's output is kept by: its call id, or the call id of its item id when it has only that
func placeKey(raw string) string {
	id, item := splitToolID(raw)
	return cmp.Or(id, fromItemID(item))
}
