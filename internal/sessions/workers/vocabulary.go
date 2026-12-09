package workers

import (
	"encoding/json"
	"fmt"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ChildSeparator joins the id of an execution and the random suffix of a child it reserved, so every descendant of an execution has the
// id of the execution as its prefix and the number of separators in an id is its depth.
const ChildSeparator = "/child:"

// MaxPayload caps the bytes of the canonical text of one receipt payload, and MaxBatch caps the rows one transcript batch carries.
const (
	MaxPayload = 4 << 20
	MaxBatch   = 1000
)

var (
	// Sidecars lists the model settings keys a worker may patch, through session.sidecars and through the settings patch of a
	// compaction, where a null value deletes its key: the usage anchor and the route it was measured on, the trim rearm size and the cold
	// credit of the compressor, the thinking a provider rejected for replay, the worktrees a conversation and its subagents work in, and
	// the time the compressor next tries a summary model it benched, which is compressor state like the trim keys
	Sidecars = []string{"_usage_anchor", "_context_route", "_proactive_prune_rearm_tokens", "_proactive_prune_cold_credit",
		"_rejected_thinking", "_worktrees", "_fallback_probe_at"}
	// Constructor lists the model settings keys the constructor upsert of a session takes, which merge beside the marker of a subagent
	// row: the settings the session runs with over those of its profile, such as its turn limit, reasoning effort and approvals, and the
	// accounts it is on
	Constructor = []string{"_settings", "_seats"}
	// MessageFields lists the keys a transcript row on the worker wire may carry. A row is the protojson object of one message with the
	// proto field names, so the keys are the field names of the message model, its row id, time, uid, tool call uids, display kind and
	// row version included. A row of a compaction, a publication or a compression append carries the same keys. The owner reads each
	// row back as a message and refuses a row with a key the message model lacks as invalid_params
	MessageFields = messageFieldNames()
	// AnnotationKeys lists the keys of a row annotation in the order the wire writes them: the row id, the stored time, the row version,
	// the stored row the caller takes in place of what it sent, the message uid, the tool call uids and the uid of the call a tool result
	// answers
	AnnotationKeys = []string{"_row_id", "timestamp", "_db_row_snapshot", "_canonical_row", "message_uid", "_tool_call_uids", "_tool_call_uid"}
)

// messageFieldNames returns the proto field names of the message model in field number order
func messageFieldNames() []string {
	fields := (&sessionsv1.Message{}).ProtoReflect().Descriptor().Fields()
	names := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		names = append(names, string(fields.Get(i).Name()))
	}
	return names
}

// Annotation is the row state a transcript write stamped on one message it was sent, which the write answers so the execution learns
// what the owner assigned. On the wire it is an object with every key of AnnotationKeys, in that order, with null for each value that is
// absent.
type Annotation struct {
	// Row is the stored row id, nil when the write stamped none
	Row *int64
	// At is the stored time in epoch seconds, nil when the write stamped none
	At *float64
	// Snapshot is the version of the stored row a later rewrite compares against, empty when the write stamped none
	Snapshot string
	// Canonical is the stored row, as the JSON object the store lent it, that the caller takes in place of what it sent: a whole row it
	// adopted, or a part of one with the marker that names the part. Nil when the write lent none
	Canonical json.RawMessage
	// UID is the uid of the message, empty when the write stamped none
	UID string
	// CallUIDs maps each provider call id of the message to the uids of its calls in call order. An id has one uid unless rows of two
	// turns folded into this one repeat it, and then it has the uid of each occurrence. Nil when the message stamped no call uid
	CallUIDs map[string][]string
	// CallUID is the uid of the call a tool result answers, empty when the write stamped none
	CallUID string
}

// Annotations returns the annotation of each message, in order, from the row state the store body set on it: the id, the time, the row
// version, the uid, the uid of each tool call and the uid of the call a tool result answers. A message the write did not store comes back
// with every value absent. Canonical stays nil, and a write that adopts a stored row sets it on that row's annotation.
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

// oneUID reports whether every uid in uids is the first one, as for calls in one reply that repeat a provider id and share its uid
func oneUID(uids []string) bool {
	for _, uid := range uids[1:] {
		if uid != uids[0] {
			return false
		}
	}
	return true
}

// annotationWire is the wire shape of an Annotation, its fields in the order of AnnotationKeys
type annotationWire struct {
	Row       *int64          `json:"_row_id"`
	At        *float64        `json:"timestamp"`
	Snapshot  *string         `json:"_db_row_snapshot"`
	Canonical json.RawMessage `json:"_canonical_row"`
	UID       *string         `json:"message_uid"`
	CallUIDs  json.RawMessage `json:"_tool_call_uids"`
	CallUID   *string         `json:"_tool_call_uid"`
}

// MarshalJSON returns the annotation as the wire carries it: every key of AnnotationKeys in order, null for an absent value, and each
// call id with one uid as that uid and with more as the list of them. A call id with no uid stays off the wire.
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

// UnmarshalJSON reads an annotation from the wire. A missing key and a null value are absent, and keys outside AnnotationKeys are
// ignored. A stored row that is neither an object nor null, and call uids that are not an object of uids or lists of uids, fail.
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
		return fmt.Errorf("the stored row of an annotation is not an object")
	}
	if len(wire.CallUIDs) > 0 && string(wire.CallUIDs) != "null" {
		var calls map[string]json.RawMessage
		if err := json.Unmarshal(wire.CallUIDs, &calls); err != nil {
			return fmt.Errorf("the tool call uids of an annotation are not an object: %w", err)
		}
		read.CallUIDs = make(map[string][]string, len(calls))
		for id, raw := range calls {
			var uids []string
			switch {
			case len(raw) > 0 && raw[0] == '"':
				var uid string
				if err := json.Unmarshal(raw, &uid); err != nil {
					return fmt.Errorf("the tool call uid of an annotation for %q does not read: %w", id, err)
				}
				uids = []string{uid}
			case len(raw) > 0 && raw[0] == '[':
				if err := json.Unmarshal(raw, &uids); err != nil || len(uids) == 0 {
					return fmt.Errorf("the tool call uids of an annotation for %q are not a list of uids", id)
				}
			default:
				return fmt.Errorf("the tool call uids of an annotation hold a value for %q that is neither a uid nor a list of uids", id)
			}
			read.CallUIDs[id] = uids
		}
	}
	*a = read
	return nil
}

// presentText returns nil for empty text, so the wire writes null for it, and the text otherwise
func presentText(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}
