package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// One entry of a tool_call as a call of its own carries it
type batchEntry struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Expand splits each tool_call of a new reply that runs 2 to toolsearch.MostCalls entries into one tool_call per entry, in order, so each
// entry is stored, approved, guarded and run as a call of its own. The first keeps the call's id and uid, each other one gets an id made
// from the call's id, its arguments and its place, the same every time. A tool_call whose entries can't be read, that runs one entry or
// more than the limit is kept whole, for the dispatcher to answer with its own message. Then every call whose id an earlier call of the
// reply has is renamed with a _d suffix, the item half of a composite id kept. The calls the reply holds after the split, and the calls each
// tool_call that was split became, by its id.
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

// Id of a call a split made, from the tool, what it is made of and its place: call_ and the first 12 hex digits of their SHA-256
func batchID(tool, made string, index int) string {
	sum := sha256.Sum256([]byte(tool + ":" + made + ":" + strconv.Itoa(index)))
	return "call_" + hex.EncodeToString(sum[:])[:12]
}

// Id a call is paired with its result by: the part of a composite id before its bar, trimmed, the whole id trimmed when that part is
// empty, and empty for a call with no id
func pairingID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// Renames, in place, each call whose id an earlier call of the list has to the id with the first free _d suffix from 2, keeping the item
// half of a composite id. A call with no id is left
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
