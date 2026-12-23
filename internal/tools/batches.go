package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// batchEntry represents a single invocation inside a tool_call batch.
type batchEntry struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Expand splits any tool_call containing 2..toolsearch.MostCalls entries into individual ToolCalls so each is stored, approved, and run separately.
// The first entry preserves the original ID and UID; subsequent entries get deterministic call_<hash> IDs, and duplicate IDs are disambiguated with _dN suffixes.
// Invalid, single-entry, or over-limit batches are left unexpanded for the dispatcher to handle. Returns the expanded list and a map of split children by parent ID.
func Expand(calls []*sessionsv1.ToolCall) ([]*sessionsv1.ToolCall, map[string][]*sessionsv1.ToolCall) {
	expanded := make([]*sessionsv1.ToolCall, 0, len(calls))
	split := map[string][]*sessionsv1.ToolCall{}
	for _, call := range calls {
		if call.GetName() != CallTool {
			expanded = append(expanded, call)
			continue
		}
		entries, refusal := toolsearch.Calls(call.GetArguments())
		if refusal != "" || len(entries) <= 1 || len(entries) > toolsearch.MostCalls {
			expanded = append(expanded, call)
			continue
		}
		parent := pairingID(call.GetId())
		children := make([]*sessionsv1.ToolCall, len(entries))
		for i, entry := range entries {
			arguments := JSON(map[string][]batchEntry{"calls": {{Name: entry.Name, Arguments: json.RawMessage(entry.Arguments)}}})
			if i == 0 {
				child := proto.Clone(call).(*sessionsv1.ToolCall)
				child.Arguments, child.Shown = arguments, ""
				children[i] = child
				continue
			}
			children[i] = &sessionsv1.ToolCall{Id: batchID(CallTool, parent+arguments, i), Name: CallTool, Arguments: arguments}
		}
		expanded = append(expanded, children...)
		split[parent] = children
	}
	distinctIDs(expanded)
	return expanded, split
}

// batchID derives a deterministic call_<12-hex> ID from the tool name, serialized payload, and entry index.
func batchID(tool, made string, index int) string {
	sum := sha256.Sum256([]byte(tool + ":" + made + ":" + strconv.Itoa(index)))
	return "call_" + hex.EncodeToString(sum[:])[:12]
}

// pairingID returns the call-matching portion of a possibly composite "<call_id>|<item_id>" identifier.
func pairingID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// distinctIDs deduplicates call IDs in place by appending _d2, _d3, ... before any "|<item>" suffix; empty IDs are left unchanged.
func distinctIDs(calls []*sessionsv1.ToolCall) {
	seen := map[string]bool{}
	for _, call := range calls {
		id, item, composite := strings.Cut(strings.TrimSpace(call.GetId()), "|")
		if id == "" {
			continue
		}
		if !seen[id] {
			seen[id] = true
			continue
		}
		fresh := ""
		for n := 2; fresh == ""; n++ {
			if candidate := fmt.Sprintf("%s_d%d", id, n); !seen[candidate] {
				fresh = candidate
			}
		}
		seen[fresh] = true
		if composite {
			fresh += "|" + item
		}
		call.Id = fresh
	}
}
