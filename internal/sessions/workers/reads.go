package workers

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Receipted read operations used by a summarizer on the worker session's lineage
// or compression chain. Receipts for context and history reads are compacted when
// the execution finishes, while lineage receipts remain replayable.
const (
	// OpCompressionContext reads the target session record, system prompt, and tool list.
	OpCompressionContext = "compression.context"
	// OpCompressionLineage reads the lineage facts for the target session.
	OpCompressionLineage = "compression.lineage"
	// OpCompressionHistory reads the conversation transcript for the target session.
	OpCompressionHistory = "compression.history"
)

// ReadOperations returns all read operations in the receipt stream.
func ReadOperations() []string {
	return []string{OpCompressionContext, OpCompressionLineage, OpCompressionHistory}
}

// TargetPayload returns the {"target": target} payload for context and lineage reads.
func TargetPayload(target string) map[string]any {
	return map[string]any{"target": target}
}

// HistoryRead is the payload for compression.history, always including all six keys.
type HistoryRead struct {
	// Target specifies the session to read the conversation from.
	Target string
	// Ancestors reads the full resume lineage ending at Target, oldest session first.
	Ancestors bool
	// Inactive includes rows deactivated by rewind or summary.
	Inactive bool
	// Repair repairs role alternation before returning messages.
	Repair bool
	// RowIDs includes the stored database row ID on each message.
	RowIDs bool
	// Compacted includes rows folded by a summary (one row per message).
	Compacted bool
}

// Payload returns the six keys for compression.history.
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

// SessionContext is the response from compression.context, containing the session
// record, stored system prompt, tool list, and summary cooldown state.
type SessionContext struct {
	// Session is the target session protobuf record (required).
	Session *sessionsv1.Session
	// SystemPrompt is the stored system prompt, or empty if unset.
	SystemPrompt string
	// Tools is the stored JSON tool list, or empty if unset.
	Tools string
	// Compression is the session's stored summary state.
	Compression CompressionState
}

// CompressionState contains the summary cooldown, streak counters, and recovery deadline stored on a session.
type CompressionState struct {
	// CooldownUntil is the failure cooldown expiry in Unix seconds, or nil if unset.
	CooldownUntil *float64
	// CooldownError is the failure diagnostic that triggered the cooldown, or nil if unset.
	CooldownError *string
	// Fallback counts consecutive summaries that used fallback handling without calling the summary model.
	Fallback int64
	// Ineffective counts consecutive compressions that freed too little context.
	Ineffective int64
	// Overload counts consecutive summaries that aborted due to an overloaded summary model.
	Overload int64
	// Recovery is the recovery deadline in Unix seconds, or nil if disarmed.
	Recovery *float64
}

// contextWire is the JSON wire encoding for SessionContext.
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

// MarshalJSON encodes SessionContext with proto field names, failing if Session is nil.
func (c SessionContext) MarshalJSON() ([]byte, error) {
	if c.Session == nil {
		return nil, errors.New("context response requires a session record")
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

// UnmarshalJSON decodes a stored context response, failing permanently if Session is missing or invalid.
func (c *SessionContext) UnmarshalJSON(data []byte) error {
	var wire contextWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionContext, err)
	}
	if wire.Session == nil || string(wire.Session) == "null" {
		return opUnreadable(OpCompressionContext, errors.New("session record is missing"))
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

// LineageView is the response from compression.lineage.
// Readable lists sessions readable by the worker, while all other fields describe the target.
type LineageView struct {
	// Readable lists sessions on the worker lineage from root to tip and its compression chain.
	Readable []string
	// Lineage lists the target's compression lineage, oldest first.
	Lineage []string
	// Root is the target conversation root, Tip is the latest compression continuation, and Resume is the resume session ID.
	Root, Tip, Resume string
	// Fork and Source describe the target's declared scope identity.
	Fork   bool
	Source string
	// ToolRoot is the session providing the tool rotation that the target follows.
	ToolRoot string
}

// lineageWire is the JSON wire encoding for LineageView.
type lineageWire struct {
	Readable []string          `json:"readable_ids"`
	Lineage  []string          `json:"lineage"`
	Root     string            `json:"root"`
	Tip      string            `json:"tip"`
	Resume   string            `json:"resume"`
	Identity []json.RawMessage `json:"identity"`
	ToolRoot string            `json:"tool_root"`
}

// MarshalJSON encodes LineageView, ensuring non-nil lists and encoding identity as [fork, source].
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

// UnmarshalJSON decodes a stored lineage response, failing permanently if lists or identity are invalid.
func (v *LineageView) UnmarshalJSON(data []byte) error {
	var wire lineageWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionLineage, err)
	}
	if wire.Readable == nil || wire.Lineage == nil || len(wire.Identity) != 2 {
		return opUnreadable(OpCompressionLineage, errors.New("lineage lists or identity pair missing"))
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

// History is the response from compression.history containing the returned messages.
type History struct {
	Messages []*sessionsv1.Message
}

// historyWire is the JSON wire encoding for History.
type historyWire struct {
	Messages []json.RawMessage `json:"messages"`
}

// MarshalJSON encodes History messages as protojson objects using proto field names.
func (h History) MarshalJSON() ([]byte, error) {
	rows, err := opMessages(h.Messages)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"messages": rows})
}

// UnmarshalJSON decodes a stored history response, failing permanently if messages are missing or invalid.
func (h *History) UnmarshalJSON(data []byte) error {
	var wire historyWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionHistory, err)
	}
	if wire.Messages == nil {
		return opUnreadable(OpCompressionHistory, errors.New("messages key is missing"))
	}
	messages, err := opStoredMessages(wire.Messages)
	if err != nil {
		return opUnreadable(OpCompressionHistory, err)
	}
	h.Messages = messages
	return nil
}

// CompressionContext runs compression.context and returns the target session record, prompt, tools, and summary state.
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

// CompressionLineage runs compression.lineage and returns lineage facts and readable session IDs for target.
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

// CompressionHistory runs compression.history and returns the loaded messages for read.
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
