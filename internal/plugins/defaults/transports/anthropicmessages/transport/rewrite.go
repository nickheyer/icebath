package transport

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rewrite updates stored content blocks after tool-call pruning or splitting, removing dropped tool_use blocks and expanding split calls while preserving thinking and text blocks.
func (r *registrant) Rewrite(raw []byte, dropped map[string]bool, split map[string][]*sessionsv1.ToolCall) []byte {
	var kept carried
	if !transport.Exact(raw, &kept) {
		return raw
	}
	gone, children := map[string]bool{}, map[string][]*sessionsv1.ToolCall{}
	for id, out := range dropped {
		if out && strings.TrimSpace(id) != "" {
			gone[toolID(id)] = true
		}
	}
	for id, calls := range split {
		children[toolID(id)] = calls
	}
	changed := false
	blocks := make([]any, 0, len(kept.Blocks))
	for _, b := range kept.Blocks {
		block, ok := b.(map[string]any)
		if !ok || kind(b) != "tool_use" {
			blocks = append(blocks, b)
			continue
		}
		if strings.TrimSpace(transport.Text(block["id"])) == "" {
			blocks = append(blocks, b)
			continue
		}
		id := toolID(transport.Text(block["id"]))
		if calls, ok := children[id]; ok {
			changed = true
			for _, call := range calls {
				if gone[toolID(call.GetId())] {
					continue
				}
				child := maps.Clone(block)
				child["id"], child["input"] = toolID(call.GetId()), arguments(call.GetArguments())
				blocks = append(blocks, child)
			}
			continue
		}
		if gone[id] {
			changed = true
			continue
		}
		blocks = append(blocks, b)
	}
	if !changed {
		return raw
	}
	kept.Blocks = blocks
	if len(kept.Details) == 0 && len(kept.Blocks) == 0 {
		return nil
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	return out
}
