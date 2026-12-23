package workers

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Row-carrying compression operations on the receipt stream. Each runs the same
// store logic as direct writes so payloads round-trip cleanly. A malformed
// payload returns invalid_params and a foreign message ID returns permission_denied.
const (
	// OpCompressionArchive compacts the worker session transcript in place.
	OpCompressionArchive = "compression.archive"
	// OpCompressionPublish publishes a compression continuation session and moves the worker onto it.
	OpCompressionPublish = "compression.publish"
	// OpCompressionAppend appends rows under the summary lock and turn lease.
	OpCompressionAppend = "compression.append"
)

// CompactionOperations returns all row-carrying compression operations in the receipt stream.
func CompactionOperations() []string {
	return []string{OpCompressionArchive, OpCompressionPublish, OpCompressionAppend}
}

// Compaction is the payload for an in-place compaction. All nine keys are always
// included, while invalid batches, roles, IDs, watermarks, or sidecar keys return invalid_params.
type Compaction struct {
	// Messages replace the folded rows, starting with the summary. Any existing message ID must belong to the worker session.
	Messages []*sessionsv1.Message
	// Patch is the model settings patch applied in the same transaction (null removes a key). Nil sends null.
	Patch map[string]any
	// Watermark is the highest active message ID covered by the summary. Nil sends null.
	Watermark *int64
	// Holder is the summary lock holder (nil when the compaction or prune is unlocked).
	Holder *string
	// Tail is the number of trailing rows in Messages retained from the summary.
	Tail int
	// Carried lists rows preserved unchanged. Always sent, using an empty list when empty.
	Carried []*sessionsv1.Message
	// Covered lists message IDs covered by the summary. Nil sends null.
	Covered []int64
	// Unresolved lists protected rows that the summary could not resolve. Nil sends null.
	Unresolved []*sessionsv1.Message
	// HeldForCAS lists protected rows to compare by version before writing. Nil sends null.
	HeldForCAS []*sessionsv1.Message
}

// Payload returns the nine compaction keys, or invalid_params if any message fails protojson encoding.
func (c Compaction) Payload() (map[string]any, error) {
	messages, err := opMessages(c.Messages)
	if err != nil {
		return nil, err
	}
	carried, err := opMessages(c.Carried)
	if err != nil {
		return nil, err
	}
	unresolved, err := opNullableMessages(c.Unresolved)
	if err != nil {
		return nil, err
	}
	held, err := opNullableMessages(c.HeldForCAS)
	if err != nil {
		return nil, err
	}
	var covered any
	if c.Covered != nil {
		ids := make([]any, len(c.Covered))
		for i, id := range c.Covered {
			ids[i] = id
		}
		covered = ids
	}
	return map[string]any{
		"messages":           messages,
		"model_config_patch": opObject(c.Patch),
		"watermark":          opOptional(c.Watermark),
		"lock_holder":        opOptional(c.Holder),
		"tail_count":         c.Tail,
		"carried_messages":   carried,
		"covered_ids":        covered,
		"unresolved_held":    unresolved,
		"held_for_cas":       held,
	}, nil
}

// ArchiveResult is the stored result of an in-place compaction, containing the active row count and per-row annotations.
type ArchiveResult struct {
	Value       int
	Annotations []Annotation
}

// archiveWire is the JSON wire encoding for ArchiveResult.
type archiveWire struct {
	Value       *int          `json:"value"`
	Annotations *[]Annotation `json:"annotations"`
}

// MarshalJSON encodes the compaction result with a non-nil annotations slice.
func (r ArchiveResult) MarshalJSON() ([]byte, error) {
	annotations := r.Annotations
	if annotations == nil {
		annotations = []Annotation{}
	}
	return json.Marshal(archiveWire{Value: &r.Value, Annotations: &annotations})
}

// UnmarshalJSON decodes a stored compaction result, failing permanently if Value or Annotations is missing.
func (r *ArchiveResult) UnmarshalJSON(data []byte) error {
	var wire archiveWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionArchive, err)
	}
	if wire.Value == nil || wire.Annotations == nil {
		return opUnreadable(OpCompressionArchive, errors.New("value or annotations missing"))
	}
	*r = ArchiveResult{Value: *wire.Value, Annotations: *wire.Annotations}
	return nil
}

// Publication is the payload for publishing a compression continuation. Use NewPublication for defaults.
type Publication struct {
	// Child is the continuation session ID.
	Child string
	// Source is the continuation surface, which must match the parent session.
	Source string
	// Messages are the initial rows of the continuation, starting with the summary.
	Messages []*sessionsv1.Message
	// Model and SystemPrompt set the continuation model and system prompt. Nil sends null.
	Model, SystemPrompt *string
	// Config sets the continuation model settings. Nil sends null.
	Config map[string]any
	// Directory and Profile repeat the parent working directory and profile for validation. Nil sends null.
	Directory, Profile *string
	// Holder is the summary lock holder for this publication.
	Holder *string
	// Lease requires checking the summary lock (must be true), and Refresh renews it for TTL seconds first.
	Lease, Refresh bool
	TTL            float64
	// Watermark is the highest covered parent message ID, and Ceiling is the maximum carried-over ID. Nil sends null.
	Watermark, Ceiling *int64
}

// NewPublication returns a Publication for child with default lease checking enabled for LeaseTTL.
func NewPublication(child, source string, messages []*sessionsv1.Message) Publication {
	return Publication{Child: child, Source: source, Messages: messages, Lease: true, TTL: LeaseTTL}
}

// Payload returns the fourteen publication keys, or invalid_params if any message fails protojson encoding.
func (p Publication) Payload() (map[string]any, error) {
	messages, err := opMessages(p.Messages)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"child_session_id":          p.Child,
		"source":                    p.Source,
		"messages":                  messages,
		"model":                     opOptional(p.Model),
		"model_config":              opObject(p.Config),
		"system_prompt":             opOptional(p.SystemPrompt),
		"cwd":                       opOptional(p.Directory),
		"profile_name":              opOptional(p.Profile),
		"compression_lock_holder":   opOptional(p.Holder),
		"require_compression_lease": p.Lease,
		"require_lease_refresh":     p.Refresh,
		"lease_ttl_seconds":         p.TTL,
		"watermark":                 opOptional(p.Watermark),
		"watermark_ceiling":         opOptional(p.Ceiling),
	}, nil
}

// PublishResult is the stored result of a publication, recording the parent-to-continuation assignment and row annotations.
type PublishResult struct {
	Parent, Session string
	Annotations     []Annotation
}

// assignmentWire is the JSON worker assignment inside a stored publication result.
type assignmentWire struct {
	Parent  string `json:"parent"`
	Session string `json:"session_id"`
}

// publishWire is the JSON wire encoding for PublishResult.
type publishWire struct {
	Value       json.RawMessage `json:"value"`
	Assignment  json.RawMessage `json:"worker_assignment"`
	Annotations []Annotation    `json:"annotations"`
}

// MarshalJSON encodes the publication result with a null value, worker assignment, and annotations.
func (r PublishResult) MarshalJSON() ([]byte, error) {
	assignment, err := json.Marshal(assignmentWire{Parent: r.Parent, Session: r.Session})
	if err != nil {
		return nil, err
	}
	annotations := r.Annotations
	if annotations == nil {
		annotations = []Annotation{}
	}
	return json.Marshal(publishWire{Value: json.RawMessage("null"), Assignment: assignment, Annotations: annotations})
}

// UnmarshalJSON decodes a stored publication result, failing permanently if worker_assignment or annotations are invalid.
func (r *PublishResult) UnmarshalJSON(data []byte) error {
	var wire publishWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionPublish, err)
	}
	var assignment assignmentWire
	if len(wire.Assignment) == 0 || wire.Assignment[0] != '{' {
		return opUnreadable(OpCompressionPublish, errors.New("worker_assignment is not a JSON object"))
	}
	if err := json.Unmarshal(wire.Assignment, &assignment); err != nil {
		return opUnreadable(OpCompressionPublish, err)
	}
	if assignment.Parent == "" || assignment.Session == "" {
		return opUnreadable(OpCompressionPublish, errors.New("worker_assignment is missing parent or session_id"))
	}
	if wire.Annotations == nil {
		return opUnreadable(OpCompressionPublish, errors.New("annotations key is missing"))
	}
	*r = PublishResult{Parent: assignment.Parent, Session: assignment.Session, Annotations: wire.Annotations}
	return nil
}

// CompressionAppend is the payload for appending rows under the summary lock and turn lease.
type CompressionAppend struct {
	Messages []*sessionsv1.Message
	// Holder is the summary lock holder and Lease is the turn lease holder. Nil sends null.
	Holder, Lease *string
	// TTL is the turn lease duration in seconds.
	TTL float64
}

// Payload returns the four append keys, or invalid_params if any message fails protojson encoding.
func (a CompressionAppend) Payload() (map[string]any, error) {
	messages, err := opMessages(a.Messages)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"messages":                messages,
		"compression_lock_holder": opOptional(a.Holder),
		"turn_lease_holder":       opOptional(a.Lease),
		"turn_lease_ttl_seconds":  a.TTL,
	}, nil
}

// CompactTranscript runs compression.archive to compact the session in place, returning the active row count and annotations.
// Returns fault.ErrCompressionInProgress if another holder owns the lock, or fault.ErrHeldRowRewritten on version mismatch.
func CompactTranscript(ctx context.Context, p Producer, compaction Compaction) (ArchiveResult, error) {
	payload, err := compaction.Payload()
	if err != nil {
		return ArchiveResult{}, err
	}
	raw, err := Send(ctx, p, OpCompressionArchive, payload)
	if err != nil {
		return ArchiveResult{}, err
	}
	var result ArchiveResult
	if err := result.UnmarshalJSON(raw); err != nil {
		return ArchiveResult{}, err
	}
	return result, nil
}

// PublishCompressionChild runs compression.publish to close the parent, create the continuation session, and move execution state
// onto it. Returns fault.ErrCompressionBusy if the lock is lost or fault.ErrCompressionPublishRefused if the parent cannot close.
func PublishCompressionChild(ctx context.Context, p Producer, publication Publication) (PublishResult, error) {
	payload, err := publication.Payload()
	if err != nil {
		return PublishResult{}, err
	}
	raw, err := Send(ctx, p, OpCompressionPublish, payload)
	if err != nil {
		return PublishResult{}, err
	}
	var result PublishResult
	if err := result.UnmarshalJSON(raw); err != nil {
		return PublishResult{}, err
	}
	return result, nil
}

// AppendCompressionTranscript runs compression.append to append rows under the summary lock and turn lease.
func AppendCompressionTranscript(ctx context.Context, p Producer, request CompressionAppend) (AppendResult, error) {
	payload, err := request.Payload()
	if err != nil {
		return AppendResult{}, err
	}
	raw, err := Send(ctx, p, OpCompressionAppend, payload)
	if err != nil {
		return AppendResult{}, err
	}
	var wire struct {
		Count       *int          `json:"count"`
		Annotations *[]Annotation `json:"annotations"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return AppendResult{}, opUnreadable(OpCompressionAppend, err)
	}
	if wire.Count == nil || wire.Annotations == nil {
		return AppendResult{}, opUnreadable(OpCompressionAppend, errors.New("count or annotations missing"))
	}
	return AppendResult{Count: *wire.Count, Annotations: *wire.Annotations}, nil
}

// opNullableMessages returns nil when messages is nil, or the wire-encoded messages otherwise.
func opNullableMessages(messages []*sessionsv1.Message) (any, error) {
	if messages == nil {
		return nil, nil
	}
	return opMessages(messages)
}

// opStoredMessages decodes stored JSON rows into protobuf messages.
func opStoredMessages(rows []json.RawMessage) ([]*sessionsv1.Message, error) {
	messages := make([]*sessionsv1.Message, 0, len(rows))
	for _, row := range rows {
		message := &sessionsv1.Message{}
		if err := protojson.Unmarshal(row, message); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// opObject returns nil when object is nil, or the map otherwise.
func opObject(object map[string]any) any {
	if object == nil {
		return nil
	}
	return object
}
