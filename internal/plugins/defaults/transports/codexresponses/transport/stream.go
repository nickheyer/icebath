package transport

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// progressDeltas lists SSE delta event types that indicate substantive model output.
var progressDeltas = []string{"response.output_text.delta", "response.reasoning_summary_text.delta", "response.text.delta", "response.audio.delta",
	"response.function_call_arguments.delta", "response.custom_tool_call_input.delta", "response.reasoning_text.delta", "response.refusal.delta"}

// isToolCallKind reports whether an item type represents a function or custom tool call.
func isToolCallKind(kind string) bool {
	return kind == "custom_tool_call" || strings.Contains(kind, "function_call")
}

// progress reports whether an SSE event represents substantive model output.
func progress(event map[string]any) bool {
	kind, _ := event["type"].(string)
	if slices.Contains(progressDeltas, kind) {
		return event["delta"] != nil && event["delta"] != ""
	}
	if kind == "response.output_item.added" {
		item, _ := event["item"].(map[string]any)
		if t, _ := item["type"].(string); isToolCallKind(t) {
			for _, field := range []string{"id", "call_id", "name", "arguments", "input"} {
				if v := item[field]; v != nil && v != "" {
					return true
				}
			}
		}
	}
	return false
}

// eventError represents an error emitted as a stream event.
type eventError struct {
	message, code, param string
}

func (e *eventError) Error() string { return e.message }

// body formats the error for the stream error classifier.
func (e *eventError) body() map[string]any {
	return map[string]any{"error": map[string]any{"message": e.message, "code": e.code, "param": e.param, "type": "error"}}
}

// streamError extracts an eventError from an SSE error event.
func streamError(event map[string]any) *eventError {
	nested, _ := event["error"].(map[string]any)
	field := func(name string) string {
		v := event[name]
		if v == nil {
			v = nested[name]
		}
		if v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	message := field("message")
	message = cmp.Or(message, "stream emitted error event")
	return &eventError{message: message, code: field("code"), param: field("param")}
}

func phase(item map[string]any) string {
	s, _ := item["phase"].(string)
	return strings.ToLower(strings.TrimSpace(s))
}

// pending tracks an in-progress function call and its streamed arguments.
type pending struct {
	item      map[string]any
	arguments string
	index     any
	sequence  int
}

// assembler reconstructs a Responses API response object from streamed SSE events.
type assembler struct {
	model       string
	text        func(string) error
	reasoning   func(string) error
	toolStart   func(string) error
	calling     bool
	terminal    bool
	completed   bool
	answerAdded bool
	sequence    int
	activePhase string
	summary     any
	state       string
	usage       map[string]any
	id          string
	incomplete  any
	failure     any
	tier        any
	items       []map[string]any
	indexes     []any
	sequences   []int
	deltas      []string
	pending     map[string]*pending
	order       []string
	announced   map[string][2]any
	phases      map[string]string
}

func newAssembler(model string) *assembler {
	return &assembler{model: model, state: "completed", pending: map[string]*pending{}, announced: map[string][2]any{}, phases: map[string]string{}}
}

func number(v any) (float64, bool) {
	n, ok := v.(float64)
	return n, ok
}

func sameIndex(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	fa, okA := number(a)
	fb, okB := number(b)
	if okA && okB {
		return fa == fb
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// pendingKey derives a stable pending map key from item ID, call ID, or output_index.
func pendingKey(item, event map[string]any) string {
	id, _ := item["id"].(string)
	callID, _ := item["call_id"].(string)
	if key := cmp.Or(strings.TrimSpace(id), strings.TrimSpace(callID)); key != "" {
		return key
	}
	if idx, ok := event["output_index"]; ok && idx != nil {
		return fmt.Sprintf("idx:%v", idx)
	}
	return ""
}

func (a *assembler) added(event map[string]any) error {
	item, _ := event["item"].(map[string]any)
	kind, _ := item["type"].(string)
	a.activePhase = ""
	if kind == "message" {
		a.activePhase = phase(item)
		if a.activePhase != "commentary" && a.activePhase != "analysis" {
			a.answerAdded = true
		}
	}
	id, _ := item["id"].(string)
	if id != "" && kind == "message" {
		a.phases[id] = a.activePhase
	}
	pKey := pendingKey(item, event)
	if _, seen := a.announced[pKey]; pKey != "" && !seen {
		entry := [2]any{a.sequence, event["output_index"]}
		a.announced[pKey] = entry
		if id != "" && id != pKey {
			a.announced[id] = entry
		}
		a.sequence++
	}
	if !isToolCallKind(kind) {
		return nil
	}
	a.calling = true
	var err error
	if name, _ := item["name"].(string); name != "" && a.toolStart != nil {
		err = a.toolStart(name)
	}
	if pKey != "" {
		order := a.announced[pKey]
		if _, exists := a.pending[pKey]; !exists {
			a.order = append(a.order, pKey)
		}
		arguments, _ := item["arguments"].(string)
		if kind == "custom_tool_call" && arguments == "" {
			arguments, _ = item["input"].(string)
		}
		if len(arguments) > transport.FrameLimit {
			const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
			return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
		}
		a.pending[pKey] = &pending{item: item, arguments: arguments, index: order[1], sequence: order[0].(int)}
	}
	return err
}

func (a *assembler) phaseOf(event map[string]any) string {
	if id, _ := event["item_id"].(string); id != "" {
		if p, ok := a.phases[id]; ok {
			return p
		}
	}
	return a.activePhase
}

func (a *assembler) textDelta(event map[string]any) error {
	delta, _ := event["delta"].(string)
	if delta == "" {
		return nil
	}
	switch a.phaseOf(event) {
	case "commentary", "analysis":
		if a.reasoning != nil {
			return a.reasoning(delta)
		}
		return nil
	}
	a.deltas = append(a.deltas, delta)
	if a.calling || a.text == nil {
		return nil
	}
	return a.text(delta)
}

// key looks up a pending call by item ID, call ID, or output index.
func (a *assembler) key(itemID, callID string, index any) (string, bool) {
	if itemID != "" {
		if _, ok := a.pending[itemID]; ok {
			return itemID, true
		}
	}
	if callID != "" {
		if _, ok := a.pending[callID]; ok {
			return callID, true
		}
		for _, key := range a.order {
			if a.pending[key].item["call_id"] == callID {
				return key, true
			}
		}
	}
	if index != nil {
		idxKey := fmt.Sprintf("idx:%v", index)
		if _, ok := a.pending[idxKey]; ok {
			return idxKey, true
		}
		for _, key := range a.order {
			if sameIndex(a.pending[key].index, index) {
				return key, true
			}
		}
	}
	return "", false
}

func (a *assembler) call(event map[string]any, kind string) error {
	a.calling = true
	itemID, _ := event["item_id"].(string)
	callID, _ := event["call_id"].(string)
	key, ok := a.key(strings.TrimSpace(itemID), strings.TrimSpace(callID), event["output_index"])
	if !ok {
		return nil
	}
	p := a.pending[key]
	const limitMsg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
	switch {
	case strings.Contains(kind, "delta"):
		delta, _ := event["delta"].(string)
		if len(p.arguments)+len(delta) > transport.FrameLimit {
			return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": limitMsg}, 0), Text: limitMsg}
		}
		p.arguments += delta
	case strings.HasSuffix(kind, "function_call_arguments.done"):
		if done, ok := event["arguments"].(string); ok {
			if len(done) > transport.FrameLimit {
				return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": limitMsg}, 0), Text: limitMsg}
			}
			p.arguments = done
		}
	case strings.HasSuffix(kind, "custom_tool_call_input.done"):
		if done, ok := event["input"].(string); ok {
			if len(done) > transport.FrameLimit {
				return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": limitMsg}, 0), Text: limitMsg}
			}
			p.arguments = done
		}
	}
	return nil
}

func (a *assembler) reasoningDelta(event map[string]any) error {
	text, _ := event["delta"].(string)
	if text == "" || a.reasoning == nil {
		return nil
	}
	if index, ok := event["summary_index"]; ok && index != nil {
		if a.summary != nil && !sameIndex(index, a.summary) {
			text = "\n\n" + text
		}
		a.summary = index
	}
	return a.reasoning(text)
}

func (a *assembler) remove(key string) {
	delete(a.pending, key)
	a.order = slices.DeleteFunc(a.order, func(k string) bool { return k == key })
}

func (a *assembler) done(event map[string]any) {
	item, _ := event["item"].(map[string]any)
	if item == nil {
		return
	}
	item = maps.Clone(item)
	a.items = append(a.items, item)
	id, _ := item["id"].(string)
	pKey := pendingKey(item, event)
	var sequence, index any
	if order, ok := a.announced[pKey]; ok {
		sequence, index = order[0], order[1]
	} else if order, ok := a.announced[id]; ok {
		sequence, index = order[0], order[1]
	}
	var keys []string
	if kind, _ := item["type"].(string); isToolCallKind(kind) {
		call, _ := item["call_id"].(string)
		call = strings.TrimSpace(call)
		if call != "" {
			for _, key := range a.order {
				if a.pending[key].item["call_id"] == call {
					keys = append(keys, key)
				}
			}
			if len(keys) == 0 {
				if key, ok := a.key(strings.TrimSpace(id), call, event["output_index"]); ok {
					keys = []string{key}
				}
			}
			sequence, index = nil, nil
		} else if key, ok := a.key(strings.TrimSpace(id), "", event["output_index"]); ok {
			keys = []string{key}
		}
		if len(keys) > 0 {
			first := a.pending[keys[0]]
			for _, key := range keys[1:] {
				if p := a.pending[key]; p.sequence < first.sequence {
					first = p
				}
			}
			sequence, index = first.sequence, first.index
			if first.arguments != "" {
				field := "arguments"
				if kind == "custom_tool_call" {
					field = "input"
				}
				if existing, _ := item[field].(string); strings.TrimSpace(existing) == "" {
					item[field] = first.arguments
				}
			}
		}
	}
	if sequence == nil {
		sequence = a.sequence
		a.sequence++
	}
	if v, ok := event["output_index"]; ok && v != nil {
		index = v
	}
	a.indexes = append(a.indexes, index)
	a.sequences = append(a.sequences, sequence.(int))
	for _, key := range keys {
		a.remove(key)
	}
}

func (a *assembler) end(event map[string]any, kind string) {
	a.terminal = true
	if response, ok := event["response"].(map[string]any); ok {
		a.usage, _ = response["usage"].(map[string]any)
		a.id, _ = response["id"].(string)
		a.tier = response["service_tier"]
		if s, ok := response["status"].(string); ok {
			a.state = s
		}
		if len(a.items) == 0 && len(a.pending) == 0 {
			if rawItems, ok := response["output"].([]any); ok {
				for idx, rawItem := range rawItems {
					if item, ok := rawItem.(map[string]any); ok && item != nil {
						a.items = append(a.items, maps.Clone(item))
						a.indexes = append(a.indexes, float64(idx))
						a.sequences = append(a.sequences, a.sequence)
						a.sequence++
					}
				}
			}
		}
		switch kind {
		case "response.incomplete":
			a.incomplete = response["incomplete_details"]
		case "response.failed":
			a.failure = response["error"]
		}
	}
	a.completed = a.completed || kind == "response.completed"
	if a.state == "" {
		a.state = strings.TrimPrefix(kind, "response.")
	}
}

// feed processes a single SSE event and reports whether it is terminal.
func (a *assembler) feed(event map[string]any) (bool, error) {
	kind, _ := event["type"].(string)
	switch kind {
	case "error":
		return false, streamError(event)
	case "response.output_item.added":
		return false, a.added(event)
	case "response.output_item.done":
		a.done(event)
		return false, nil
	case "response.completed", "response.incomplete", "response.failed":
		a.end(event, kind)
		return true, nil
	case "response.refusal.delta":
		if refusal, _ := event["delta"].(string); refusal != "" {
			a.deltas = append(a.deltas, refusal)
		}
		return false, nil
	}
	switch {
	case strings.Contains(kind, "output_text.delta"):
		return false, a.textDelta(event)
	case strings.Contains(kind, "function_call"), strings.Contains(kind, "custom_tool_call_input"):
		return false, a.call(event, kind)
	case strings.Contains(kind, "reasoning") && strings.Contains(kind, "delta"):
		return false, a.reasoningDelta(event)
	}
	return false, nil
}

// settled returns completed items and any remaining pending calls in output order.
func (a *assembler) settled() []map[string]any {
	type entry struct {
		index    any
		sequence int
		item     map[string]any
	}
	var entries []entry
	for i, item := range a.items {
		entries = append(entries, entry{a.indexes[i], a.sequences[i], item})
	}
	for _, key := range a.order {
		p := a.pending[key]
		itemKind, _ := p.item["type"].(string)
		itemKind = cmp.Or(itemKind, "function_call")
		built := map[string]any{"type": itemKind, "id": p.item["id"], "call_id": p.item["call_id"],
			"name": p.item["name"], "status": "completed"}
		if itemKind == "custom_tool_call" {
			built["input"] = p.arguments
		} else {
			built["arguments"] = cmp.Or(strings.TrimSpace(p.arguments), "{}")
		}
		entries = append(entries, entry{p.index, p.sequence, built})
	}
	indexed, comparable := true, true
	for _, e := range entries {
		if e.index == nil {
			indexed = false
			break
		}
		if _, ok := number(e.index); !ok {
			comparable = false
		}
	}
	switch {
	case indexed && comparable:
		sort.SliceStable(entries, func(i, j int) bool {
			a, _ := number(entries[i].index)
			b, _ := number(entries[j].index)
			return a < b
		})
	case !indexed:
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].sequence < entries[j].sequence })
	}
	out := make([]map[string]any, len(entries))
	for i, e := range entries {
		out[i] = e.item
	}
	return out
}

// short reports whether an unexpectedly closed stream has incomplete calls or no completed tool calls.
func (a *assembler) short() bool {
	return len(a.pending) > 0 || !slices.ContainsFunc(a.items, func(item map[string]any) bool {
		kind, _ := item["type"].(string)
		return kind == "custom_tool_call" || strings.Contains(kind, "function_call")
	})
}

// result builds the assembled Responses API response object.
func (a *assembler) result() map[string]any {
	output := slices.Clone(a.items)
	if a.completed {
		output = a.settled()
	}
	answered := slices.ContainsFunc(output, func(item map[string]any) bool {
		p := phase(item)
		return item["type"] == "message" && p != "commentary" && p != "analysis"
	})
	if len(a.deltas) > 0 && (len(output) == 0 && !a.calling || a.terminal && a.answerAdded && !answered) {
		message := map[string]any{"type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": strings.Join(a.deltas, "")}}}
		first := slices.IndexFunc(output, func(item map[string]any) bool {
			t, _ := item["type"].(string)
			return isToolCallKind(t)
		})
		if first < 0 {
			first = len(output)
		}
		output = slices.Insert(output, first, message)
	}
	list := make([]any, len(output))
	for i, item := range output {
		list[i] = item
	}
	response := map[string]any{"output": list, "output_text": strings.Join(a.deltas, ""), "status": a.state, "id": a.id, "model": a.model,
		"incomplete_details": a.incomplete, "error": a.failure, "service_tier": a.tier}
	if a.usage != nil {
		response["usage"] = a.usage
	}
	return response
}
