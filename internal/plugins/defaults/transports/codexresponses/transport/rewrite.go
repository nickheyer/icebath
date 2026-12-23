package transport

import (
	"cmp"
	"encoding/json"
	"maps"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rewrite updates stored call output indices and custom call metadata when tool calls are split into child calls or dropped before saving.
func (r *registrant) Rewrite(raw []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte {
	var kept carried
	if json.Unmarshal(raw, &kept) != nil || len(kept.Calls) == 0 && len(kept.CallKinds) == 0 {
		return raw
	}
	calls := maps.Clone(kept.Calls)
	kinds := maps.Clone(kept.CallKinds)
	params := maps.Clone(kept.CallParams)
	assigned := map[string]bool{}
	changed := false
	for parent, children := range split {
		pk := placeKey(parent)
		key, hasAt := kept.callKey(pk)
		kindKey, hasKind := callEntry(kept.CallKinds, pk)
		paramKey, hasParam := callEntry(kept.CallParams, pk)
		if !hasAt && !hasKind && !hasParam {
			continue
		}
		at := kept.Calls[key]
		kind := kept.CallKinds[kindKey]
		param := kept.CallParams[paramKey]
		if hasAt {
			delete(calls, key)
		}
		if hasKind {
			delete(kinds, kindKey)
		}
		if hasParam {
			delete(params, paramKey)
		}
		changed = true
		for _, child := range children {
			id := placeKey(child.GetId())
			if id == "" || dropped[child.GetId()] || dropped[id] {
				continue
			}
			assigned[id] = true
			if hasAt {
				calls[id] = at
			}
			if hasKind {
				kinds[id] = kind
			}
			if hasParam {
				params[id] = param
			}
		}
	}
	for id := range dropped {
		pk := placeKey(id)
		if key, ok := kept.callKey(pk); ok && !assigned[key] {
			if _, held := calls[key]; held {
				delete(calls, key)
				changed = true
			}
		}
		if key, ok := callEntry(kept.CallKinds, pk); ok && !assigned[key] {
			if _, held := kinds[key]; held {
				delete(kinds, key)
				changed = true
			}
		}
		if key, ok := callEntry(kept.CallParams, pk); ok && !assigned[key] {
			if _, held := params[key]; held {
				delete(params, key)
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	kept.Calls = calls
	if len(calls) == 0 {
		kept.Calls = nil
	}
	kept.CallKinds = kinds
	if len(kinds) == 0 {
		kept.CallKinds = nil
	}
	kept.CallParams = params
	if len(params) == 0 {
		kept.CallParams = nil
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
