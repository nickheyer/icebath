package transport

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The carrier of a Converse reply as it is stored, each block kept as written, so a block that is not rewritten goes back byte for byte
// with its signature
type storedCarrier struct {
	Details json.RawMessage   `json:"details,omitempty"`
	Blocks  []json.RawMessage `json:"blocks,omitempty"`
}

// Rewrite returns the carrier of a Converse reply without the toolUse blocks of the calls dropped, by id, and with the toolUse block of each
// call split, by the id it had, replaced by one block per child that is not dropped, under the child's id with the child's input. The
// reasoning, its signatures, every other block and the order stay as they were, as Converse refuses a tool use that has no result. The
// carrier as given when it names none of them, nil when nothing is left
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

// usedID returns the toolUseId of a toolUse block, empty for any other block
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

// splitUse returns the blocks of a split call's toolUse block, one for each child that is not dropped: the block as it was under the child's
// id with the child's input decoded, named as the call was sent unless the child is another tool than the call itself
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

// holds reports whether the stored details hold any entry
func holds(details json.RawMessage) bool {
	trimmed := bytes.TrimSpace(details)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("[]"))
}
