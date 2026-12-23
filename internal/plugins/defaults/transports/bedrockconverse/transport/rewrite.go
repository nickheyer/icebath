package transport

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// storedCarrier preserves raw JSON blocks so untouched signed blocks remain byte-for-byte identical.
type storedCarrier struct {
	Details json.RawMessage   `json:"details,omitempty"`
	Blocks  []json.RawMessage `json:"blocks,omitempty"`
}

// Rewrite updates stored Converse blocks after tool-call pruning or splitting, removing dropped toolUse blocks and expanding split calls while preserving reasoning and block order.
func (r *registrant) Rewrite(carrier []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte {
	var stored storedCarrier
	if json.Unmarshal(carrier, &stored) != nil {
		return carrier
	}
	changed := false
	blocks := make([]json.RawMessage, 0, len(stored.Blocks))
	for _, raw := range stored.Blocks {
		id := usedID(raw)
		children, splitting := split[id]
		switch {
		case id == "":
			blocks = append(blocks, raw)
		case splitting:
			changed = true
			blocks = append(blocks, splitUse(raw, children, dropped)...)
		case dropped[id]:
			changed = true
		default:
			blocks = append(blocks, raw)
		}
	}
	if !changed {
		return carrier
	}
	stored.Blocks = blocks
	if len(blocks) == 0 && !holds(stored.Details) {
		return nil
	}
	out, err := json.Marshal(stored)
	if err != nil {
		return carrier
	}
	return out
}

// usedID returns the toolUseId of a toolUse block, or empty for other blocks.
func usedID(raw json.RawMessage) string {
	var block struct {
		ToolUse *struct {
			ID string `json:"toolUseId"`
		} `json:"toolUse"`
	}
	if json.Unmarshal(raw, &block) != nil || block.ToolUse == nil {
		return ""
	}
	return strings.TrimSpace(block.ToolUse.ID)
}

// splitUse expands a split toolUse block into one block per non-dropped child call.
func splitUse(raw json.RawMessage, children []*sessionsv1.ToolCall, dropped map[string]bool) []json.RawMessage {
	var block map[string]any
	if !exact(raw, &block) || block == nil {
		return []json.RawMessage{raw}
	}
	use, ok := block["toolUse"].(map[string]any)
	if !ok {
		return []json.RawMessage{raw}
	}
	var out []json.RawMessage
	for _, child := range children {
		if dropped[child.GetId()] {
			continue
		}
		tool := maps.Clone(use)
		tool["toolUseId"] = child.GetId()
		if child.GetName() != children[0].GetName() {
			tool["name"] = child.GetName()
		}
		tool["input"] = arguments(child.GetArguments())
		next := maps.Clone(block)
		next["toolUse"] = tool
		if data, err := json.Marshal(next); err == nil {
			out = append(out, data)
		}
	}
	return out
}

// holds reports whether stored details contain a non-empty JSON array.
func holds(details json.RawMessage) bool {
	trimmed := bytes.TrimSpace(details)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("[]"))
}
