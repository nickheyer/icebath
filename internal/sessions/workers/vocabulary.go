package workers

import (
	"encoding/json"
	"fmt"
	"sync"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ChildSeparator separates a parent execution ID from each child suffix, so separator count equals depth.
const ChildSeparator = "/child:"

// Wire size limits for receipt payloads and transcript append batches.
const (
	MaxPayload = 4 << 20
	MaxBatch   = 1000
)

var (
	// Sidecars lists the model settings keys that workers can patch via session.sidecars or compaction.
	Sidecars = []string{"_usage_anchor", "_context_route", "_proactive_prune_rearm_tokens", "_proactive_prune_cold_credit",
		"_rejected_thinking", "_worktrees", "_fallback_probe_at"}
	// Constructor lists the model settings keys accepted by session.create.
	Constructor = []string{"_settings", "_seats"}
	// MessageFields lists the permitted protojson field names for transcript messages on the worker wire.
	MessageFields = sync.OnceValue(messageFieldNames)
	// AnnotationKeys lists the JSON keys for a row Annotation in wire order.
	AnnotationKeys = []string{"_row_id", "timestamp", "_db_row_snapshot", "_canonical_row", "message_uid", "_tool_call_uids", "_tool_call_uid"}
)

// messageFieldNames returns the proto field names of sessionsv1.Message in field number order.
func messageFieldNames() []string {
	fields := (&sessionsv1.Message{}).ProtoReflect().Descriptor().Fields()
	names := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		names = append(names, string(fields.Get(i).Name()))
	}
	return names
}

// Annotation contains the row metadata assigned by the store for a single written transcript message.
type Annotation struct {
	// Row is the assigned database row ID, or nil if unset.
	Row *int64
	// At is the stored message timestamp in epoch seconds, or nil if unset.
	At *float64
	// Snapshot is the row version token for optimistic concurrency checks, or empty if unset.
	Snapshot string
	// Canonical is the stored JSON row or partial marker returned to replace the caller's message, or nil.
	Canonical json.RawMessage
	// UID is the assigned message UID, or empty if unset.
	UID string
	// CallUIDs maps each provider tool call ID to its assigned UID(s) in call order.
	CallUIDs map[string][]string
	// CallUID is the tool call UID answered by a tool result message, or empty if unset.
	CallUID string
}

// Annotations extracts per-message Annotation metadata from stored protobuf messages.
func Annotations(stored []*sessionsv1.Message) []Annotation {
	notes := make([]Annotation, len(stored))
	for i, message := range stored {
		note := Annotation{Snapshot: message.GetVersion(), UID: message.GetUid(), CallUID: message.GetToolCallUid()}
		if id := message.GetId(); id != 0 {
			note.Row = &id
		}
		if stamp := message.GetTime(); stamp != nil {
			at := float64(stamp.AsTime().UnixNano()) / 1e9
			note.At = &at
		}
		for _, call := range message.GetToolCalls() {
			id, uid := call.GetId(), call.GetUid()
			if id == "" || uid == "" {
				continue
			}
			if note.CallUIDs == nil {
				note.CallUIDs = map[string][]string{}
			}
			note.CallUIDs[id] = append(note.CallUIDs[id], uid)
		}
		for id, uids := range note.CallUIDs {
			if oneUID(uids) {
				note.CallUIDs[id] = uids[:1]
			}
		}
		notes[i] = note
	}
	return notes
}

// oneUID reports whether all elements in uids match uids[0].
func oneUID(uids []string) bool {
	for _, uid := range uids[1:] {
		if uid != uids[0] {
			return false
		}
	}
	return true
}

// annotationWire is the JSON wire encoding for Annotation in AnnotationKeys order.
type annotationWire struct {
	Row       *int64          `json:"_row_id"`
	At        *float64        `json:"timestamp"`
	Snapshot  *string         `json:"_db_row_snapshot"`
	Canonical json.RawMessage `json:"_canonical_row"`
	UID       *string         `json:"message_uid"`
	CallUIDs  json.RawMessage `json:"_tool_call_uids"`
	CallUID   *string         `json:"_tool_call_uid"`
}

// MarshalJSON encodes Annotation with all AnnotationKeys present, compacting single-element CallUIDs slices to strings.
func (a Annotation) MarshalJSON() ([]byte, error) {
	wire := annotationWire{Row: a.Row, At: a.At, Snapshot: presentText(a.Snapshot), Canonical: a.Canonical, UID: presentText(a.UID),
		CallUID: presentText(a.CallUID)}
	if len(a.Canonical) == 0 {
		wire.Canonical = nil
	}
	if a.CallUIDs != nil {
		calls := make(map[string]any, len(a.CallUIDs))
		for id, uids := range a.CallUIDs {
			switch len(uids) {
			case 0:
			case 1:
				calls[id] = uids[0]
			default:
				calls[id] = uids
			}
		}
		data, err := json.Marshal(calls)
		if err != nil {
			return nil, err
		}
		wire.CallUIDs = data
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes an Annotation from JSON wire bytes, ignoring unknown keys.
func (a *Annotation) UnmarshalJSON(data []byte) error {
	var wire annotationWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	read := Annotation{Row: wire.Row, At: wire.At}
	for _, text := range []struct {
		from *string
		to   *string
	}{{wire.Snapshot, &read.Snapshot}, {wire.UID, &read.UID}, {wire.CallUID, &read.CallUID}} {
		if text.from != nil {
			*text.to = *text.from
		}
	}
	switch canonical := string(wire.Canonical); {
	case canonical == "" || canonical == "null":
	case canonical[0] == '{':
		read.Canonical = wire.Canonical
	default:
		return fmt.Errorf("annotation _canonical_row is not a JSON object")
	}
	if len(wire.CallUIDs) > 0 && string(wire.CallUIDs) != "null" {
		var calls map[string]json.RawMessage
		if err := json.Unmarshal(wire.CallUIDs, &calls); err != nil {
			return fmt.Errorf("annotation _tool_call_uids is not a JSON object: %w", err)
		}
		read.CallUIDs = make(map[string][]string, len(calls))
		for id, raw := range calls {
			var uids []string
			switch {
			case len(raw) > 0 && raw[0] == '"':
				var uid string
				if err := json.Unmarshal(raw, &uid); err != nil {
					return fmt.Errorf("annotation tool call UID for %q is invalid: %w", id, err)
				}
				uids = []string{uid}
			case len(raw) > 0 && raw[0] == '[':
				if err := json.Unmarshal(raw, &uids); err != nil || len(uids) == 0 {
					return fmt.Errorf("annotation tool call UIDs for %q must be a non-empty list of strings", id)
				}
			default:
				return fmt.Errorf("annotation tool call UIDs for %q must be a string or list of strings", id)
			}
			read.CallUIDs[id] = uids
		}
	}
	*a = read
	return nil
}

// presentText returns nil when text is empty, or a pointer to text otherwise.
func presentText(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}
