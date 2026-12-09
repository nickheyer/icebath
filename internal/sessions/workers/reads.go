package workers

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The receipted reads a summarizer makes through its execution. Each names a target session it must be able to read: a session on the
// lineage of the worker session from its root to its tip, or on the compression chain of the worker session. Any other target is
// permission_denied, and a target that is not identity text is invalid_params. Each read is one operation of the receipt stream, so the
// fences and the replay of a stored receipt answer before the payload is judged, and a refused read leaves the sequence free. A read
// changes no row, so it leaves the runtime revision alone. Its receipt replays the answer recorded at the time until the execution ends.
// Then the store compacts every receipt whose answer has a session or messages key, so a late replay of a context or history read is
// stale_generation, while a lineage receipt keeps its answer.
const (
	// OpCompressionContext reads the record of the target session with its stored system prompt and tool list
	OpCompressionContext = "compression.context"
	// OpCompressionLineage reads the lineage facts of the target session
	OpCompressionLineage = "compression.lineage"
	// OpCompressionHistory reads the conversation of the target session the way the model or the user reads it
	OpCompressionHistory = "compression.history"
)

// ReadOperations returns every read operation of the receipt stream, the closed family a store runs for the typed verbs in this file.
func ReadOperations() []string {
	return []string{OpCompressionContext, OpCompressionLineage, OpCompressionHistory}
}

// TargetPayload returns the payload of a context read or a lineage read: the one key target, naming the session to read.
func TargetPayload(target string) map[string]any {
	return map[string]any{"target": target}
}

// HistoryRead is the payload of a history read: the target session and the five switches of the read. The store refuses a payload with
// any other key or with a switch that is not a bool as invalid_params, after the fences.
type HistoryRead struct {
	// Target names the session whose conversation the read returns
	Target string
	// Ancestors reads the whole resume lineage that ends at the target, oldest session first, in place of the target alone
	Ancestors bool
	// Inactive reads every row, the rows a rewind or a summary took out of the model view included
	Inactive bool
	// Repair mends the role order of the rows the way a resume does before the model reads them
	Repair bool
	// RowIDs keeps the stored row id on each message
	RowIDs bool
	// Compacted reads the rows a summary folded away as well, one row for each message: the row the user sees. Without Inactive it is the
	// view the user sees, where a message whose newest row was removed stays hidden
	Compacted bool
}

// Payload returns the six keys of the read.
func (h HistoryRead) Payload() map[string]any {
	return map[string]any{
		"target":             h.Target,
		"include_ancestors":  h.Ancestors,
		"include_inactive":   h.Inactive,
		"repair_alternation": h.Repair,
		"include_row_ids":    h.RowIDs,
		"include_compacted":  h.Compacted,
	}
}

// SessionContext is the answer of a context read: the whole record of the target session, its fork point included, with the system
// prompt and the tool list it stored. On the wire the record is the session key, so the store compacts the receipt once the execution
// ends, and the prompt and the tool list sit beside it under system_prompt and tool_names, with the summary state under the column names
// the session row keeps it in.
type SessionContext struct {
	// Session is the record of the target session, which every answer has
	Session *sessionsv1.Session
	// SystemPrompt is the stored system prompt of the target, empty when it stored none
	SystemPrompt string
	// Tools is the stored tool list of the target as its JSON text, empty when it stored none
	Tools string
	// Compression is the summary state the target session keeps beside its record, as stored
	Compression CompressionState
}

// CompressionState is the summary state a session keeps beside its record, each value as stored: the failure cooldown, the three counts
// and the recovery deadline. A summarizer guards its next summary with it.
type CompressionState struct {
	// CooldownUntil is when the summary failure cooldown ends in Unix seconds, nil when none is stored
	CooldownUntil *float64
	// CooldownError is the diagnostic of the summary failure that set the cooldown, nil when none is stored
	CooldownError *string
	// Fallback counts the summaries in a row that fell back to the plain cut without the summary model
	Fallback int64
	// Ineffective counts the compressions in a row that left the context about as large as before
	Ineffective int64
	// Overload counts the summaries in a row that gave up on a summary model that stayed overloaded
	Overload int64
	// Recovery is when the recovery clock runs out in Unix seconds, any finite number as written, nil when the clock is not armed
	Recovery *float64
}

// contextWire is the wire shape of a SessionContext
type contextWire struct {
	Session       json.RawMessage `json:"session"`
	SystemPrompt  string          `json:"system_prompt"`
	Tools         string          `json:"tool_names"`
	CooldownUntil *float64        `json:"compression_failure_cooldown_until"`
	CooldownError *string         `json:"compression_failure_error"`
	Fallback      int64           `json:"compression_fallback_streak"`
	Ineffective   int64           `json:"compression_ineffective_count"`
	Overload      int64           `json:"compression_overload_streak"`
	Recovery      *float64        `json:"compression_recovery_deadline"`
}

// MarshalJSON returns the answer the store records for a context read: the record as protojson writes it with the proto field names,
// beside the prompt, the tool list and the summary state. A context without a record has no answer, so it fails.
func (c SessionContext) MarshalJSON() ([]byte, error) {
	if c.Session == nil {
		return nil, errors.New("a context answer needs the session record")
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(c.Session)
	if err != nil {
		return nil, err
	}
	state := c.Compression
	return json.Marshal(contextWire{Session: data, SystemPrompt: c.SystemPrompt, Tools: c.Tools, CooldownUntil: state.CooldownUntil,
		CooldownError: state.CooldownError, Fallback: state.Fallback, Ineffective: state.Ineffective, Overload: state.Overload,
		Recovery: state.Recovery})
}

// UnmarshalJSON reads a recorded context answer. An answer without a session record, or with a record that does not decode, is a
// permanent store failure.
func (c *SessionContext) UnmarshalJSON(data []byte) error {
	var wire contextWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionContext, err)
	}
	if wire.Session == nil || string(wire.Session) == "null" {
		return opUnreadable(OpCompressionContext, errors.New("the session record is missing"))
	}
	session := &sessionsv1.Session{}
	if err := protojson.Unmarshal(wire.Session, session); err != nil {
		return opUnreadable(OpCompressionContext, err)
	}
	*c = SessionContext{Session: session, SystemPrompt: wire.SystemPrompt, Tools: wire.Tools, Compression: CompressionState{
		CooldownUntil: wire.CooldownUntil, CooldownError: wire.CooldownError, Fallback: wire.Fallback, Ineffective: wire.Ineffective,
		Overload: wire.Overload, Recovery: wire.Recovery}}
	return nil
}

// LineageView is the answer of a lineage read. Readable lists the sessions the worker may read, computed for the worker session and
// not for the target, so an id can repeat in it. Every other field is a fact about the target.
type LineageView struct {
	// Readable lists the worker session lineage from its root to its tip, followed by its compression chain
	Readable []string
	// Lineage lists the compression lineage of the target, oldest first
	Lineage []string
	// Root is the conversation root of the target, Tip the newest continuation in its compression chain and Resume the session a resume
	// of the target opens
	Root, Tip, Resume string
	// Fork and Source are the declared scope identity of the target: whether it is an explicit fork child, and the surface its scope
	// was declared on
	Fork   bool
	Source string
	// ToolRoot is the session whose tool rotation the target follows
	ToolRoot string
}

// lineageWire is the wire shape of a LineageView. Identity is the pair [fork, source]
type lineageWire struct {
	Readable []string          `json:"readable_ids"`
	Lineage  []string          `json:"lineage"`
	Root     string            `json:"root"`
	Tip      string            `json:"tip"`
	Resume   string            `json:"resume"`
	Identity []json.RawMessage `json:"identity"`
	ToolRoot string            `json:"tool_root"`
}

// MarshalJSON returns the answer the store records for a lineage read. A nil list goes out as an empty list, and the scope identity as
// the pair [fork, source].
func (v LineageView) MarshalJSON() ([]byte, error) {
	fork, err := json.Marshal(v.Fork)
	if err != nil {
		return nil, err
	}
	source, err := json.Marshal(v.Source)
	if err != nil {
		return nil, err
	}
	readable, lineage := v.Readable, v.Lineage
	if readable == nil {
		readable = []string{}
	}
	if lineage == nil {
		lineage = []string{}
	}
	return json.Marshal(lineageWire{Readable: readable, Lineage: lineage, Root: v.Root, Tip: v.Tip, Resume: v.Resume,
		Identity: []json.RawMessage{fork, source}, ToolRoot: v.ToolRoot})
}

// UnmarshalJSON reads a recorded lineage answer. An answer without the two lists, or whose identity is not a pair of a bool and a
// string, is a permanent store failure.
func (v *LineageView) UnmarshalJSON(data []byte) error {
	var wire lineageWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionLineage, err)
	}
	if wire.Readable == nil || wire.Lineage == nil || len(wire.Identity) != 2 {
		return opUnreadable(OpCompressionLineage, errors.New("the lists or the scope identity pair are missing"))
	}
	read := LineageView{Readable: wire.Readable, Lineage: wire.Lineage, Root: wire.Root, Tip: wire.Tip, Resume: wire.Resume,
		ToolRoot: wire.ToolRoot}
	if err := json.Unmarshal(wire.Identity[0], &read.Fork); err != nil {
		return opUnreadable(OpCompressionLineage, err)
	}
	if err := json.Unmarshal(wire.Identity[1], &read.Source); err != nil {
		return opUnreadable(OpCompressionLineage, err)
	}
	*v = read
	return nil
}

// History is the answer of a history read: the messages of the conversation in the order the read gives them. On the wire they are the
// messages key, so the store compacts the receipt once the execution ends.
type History struct {
	Messages []*sessionsv1.Message
}

// historyWire is the wire shape of a History
type historyWire struct {
	Messages []json.RawMessage `json:"messages"`
}

// MarshalJSON returns the answer the store records for a history read: each message as its protojson object with the proto field
// names.
func (h History) MarshalJSON() ([]byte, error) {
	rows, err := opMessages(h.Messages)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"messages": rows})
}

// UnmarshalJSON reads a recorded history answer. An answer without the messages list, or with a row that does not decode into a
// message, is a permanent store failure.
func (h *History) UnmarshalJSON(data []byte) error {
	var wire historyWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionHistory, err)
	}
	if wire.Messages == nil {
		return opUnreadable(OpCompressionHistory, errors.New("the messages key is missing"))
	}
	messages, err := opStoredMessages(wire.Messages)
	if err != nil {
		return opUnreadable(OpCompressionHistory, err)
	}
	h.Messages = messages
	return nil
}

// CompressionContext runs compression.context with {"target"} and answers the whole record of target with its stored system prompt and
// tool list, the record a replay recorded then while the execution lives.
func CompressionContext(ctx context.Context, p Producer, target string) (SessionContext, error) {
	raw, err := Send(ctx, p, OpCompressionContext, TargetPayload(target))
	if err != nil {
		return SessionContext{}, err
	}
	var answer SessionContext
	if err := answer.UnmarshalJSON(raw); err != nil {
		return SessionContext{}, err
	}
	return answer, nil
}

// CompressionLineage runs compression.lineage with {"target"} and answers the lineage facts of target, with the sessions the execution
// may read.
func CompressionLineage(ctx context.Context, p Producer, target string) (LineageView, error) {
	raw, err := Send(ctx, p, OpCompressionLineage, TargetPayload(target))
	if err != nil {
		return LineageView{}, err
	}
	var answer LineageView
	if err := answer.UnmarshalJSON(raw); err != nil {
		return LineageView{}, err
	}
	return answer, nil
}

// CompressionHistory runs compression.history with the six keys of read and answers the conversation the way the store loads it for
// the model or the user: the resume lineage with Ancestors, every row with Inactive, and one row for each message with Compacted.
func CompressionHistory(ctx context.Context, p Producer, read HistoryRead) ([]*sessionsv1.Message, error) {
	raw, err := Send(ctx, p, OpCompressionHistory, read.Payload())
	if err != nil {
		return nil, err
	}
	var answer History
	if err := answer.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return answer.Messages, nil
}
