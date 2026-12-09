package workers

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The compression writes that carry rows. Each runs the owner's own body inside the receipt: the in-place compaction, the publication of
// a continuation, and the append, so a worker write and a direct write of the same change can't drift apart. Each record below builds the
// payload the producer sends key for key, so a receipt committed from a raw payload replays through the record and the other way round.
// The store judges the payload after the receipt fences and the replay: a malformed payload is invalid_params, and a row whose message
// id is not a row of the worker session is permission_denied. A refusal commits nothing and leaves the sequence free.
const (
	// OpCompressionArchive compacts the transcript of the worker session in place
	OpCompressionArchive = "compression.archive"
	// OpCompressionPublish publishes the compression continuation of the worker session and moves the worker onto it
	OpCompressionPublish = "compression.publish"
	// OpCompressionAppend appends rows under the summary lock and the turn lease
	OpCompressionAppend = "compression.append"
)

// CompactionOperations returns every row-carrying compression operation of the receipt stream, the closed family a store runs for the
// typed verbs in this file.
func CompactionOperations() []string {
	return []string{OpCompressionArchive, OpCompressionPublish, OpCompressionAppend}
}

// Compaction is the payload of an in-place compaction: the rows that replace the folded part of the transcript, the sidecar patch, the
// watermark the summary covered, the summary lock holder, the tail the replacement carries and the proofs about held rows. Its payload
// always has all nine keys. The store refuses rows past MaxBatch or with a role other than user, assistant, system or tool, a held-row
// list that is not a list of messages, a covered id below 1, a negative watermark or tail, a holder that is not identity text and a
// patch key outside Sidecars as invalid_params.
type Compaction struct {
	// Messages replace the folded rows, the summary first. A message that carries a stored message id must be a row of the worker session
	Messages []*sessionsv1.Message
	// Patch is the model settings patch the compaction applies in the same transaction, a null value removing its key. A nil patch
	// sends null
	Patch map[string]any
	// Watermark is the highest active message id the summary covered. Nil sends null
	Watermark *int64
	// Holder is the summary lock holder the compaction runs under. It is nil for a compaction without a lock, a small compaction or a
	// prune, which the held-row proofs fence instead
	Holder *string
	// Tail counts the rows at the end of Messages that carry the tail the summary kept
	Tail int
	// Carried lists the rows the replacement carries over unchanged. Its key is always sent, as an empty list when there are none
	Carried []*sessionsv1.Message
	// Covered lists the message ids the summary covered. A nil list sends null
	Covered []int64
	// Unresolved lists the held rows the summary could not resolve. A nil list sends null
	Unresolved []*sessionsv1.Message
	// HeldForCAS lists the held rows the compaction compares before it writes, each with the version it read. A nil list sends null
	HeldForCAS []*sessionsv1.Message
}

// Payload returns the nine keys of the compaction. A message with no protojson form, in any of its row lists, is an invalid_params
// refusal.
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

// ArchiveResult is the stored result of an in-place compaction: Value counts the active rows after it, and Annotations holds the row
// state the store stamped on each replacement message, in the order of Messages.
type ArchiveResult struct {
	Value       int
	Annotations []Annotation
}

// archiveWire is the wire shape of an ArchiveResult. A null for either key is no result
type archiveWire struct {
	Value       *int          `json:"value"`
	Annotations *[]Annotation `json:"annotations"`
}

// MarshalJSON returns the result the store records for a compaction: the value and the annotations, an empty list for none.
func (r ArchiveResult) MarshalJSON() ([]byte, error) {
	annotations := r.Annotations
	if annotations == nil {
		annotations = []Annotation{}
	}
	return json.Marshal(archiveWire{Value: &r.Value, Annotations: &annotations})
}

// UnmarshalJSON reads a stored compaction result. A result whose value is not a whole number, or whose annotations are not a list, is a
// permanent store failure.
func (r *ArchiveResult) UnmarshalJSON(data []byte) error {
	var wire archiveWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionArchive, err)
	}
	if wire.Value == nil || wire.Annotations == nil {
		return opUnreadable(OpCompressionArchive, errors.New("the value or the annotations are missing"))
	}
	*r = ArchiveResult{Value: *wire.Value, Annotations: *wire.Annotations}
	return nil
}

// Publication is the payload of the publication of a compression continuation: the fourteen keys of the publish, without the parent,
// which is the worker session. NewPublication fills the defaults. The store refuses a child id or a lock holder that is not identity
// text, a lease other than true, a lease time outside 0.1 to 3600 seconds and a negative watermark as invalid_params. A surface, folder
// or profile that differs from the parent, a lineage the parent does not have and a child id that exists are permission_denied, and a
// parent with no registered or running execution is stale_generation.
type Publication struct {
	// Child is the id of the continuation session
	Child string
	// Source is the surface the continuation takes, which must be the surface of the parent
	Source string
	// Messages are the first rows of the continuation, the summary first
	Messages []*sessionsv1.Message
	// Model and SystemPrompt set the model and the system prompt of the continuation. Nil sends null
	Model, SystemPrompt *string
	// Config is the model settings of the continuation. A nil map sends null
	Config map[string]any
	// Directory and Profile repeat the folder and the profile of the parent, which the store checks. Nil sends null
	Directory, Profile *string
	// Holder is the summary lock holder the publication runs under
	Holder *string
	// Lease asks the store to check the summary lock, the only value it accepts, and Refresh asks it to renew the lock for TTL seconds
	// before the check
	Lease, Refresh bool
	TTL            float64
	// Watermark is the highest active message id of the parent the summary covered, and Ceiling the highest message id the publication
	// may carry over. Nil sends null
	Watermark, Ceiling *int64
}

// NewPublication returns the publication of the continuation child with its first rows and the defaults: the lock checked and not
// renewed, with a lease time of LeaseTTL.
func NewPublication(child, source string, messages []*sessionsv1.Message) Publication {
	return Publication{Child: child, Source: source, Messages: messages, Lease: true, TTL: LeaseTTL}
}

// Payload returns the fourteen keys of the publication. A message with no protojson form is an invalid_params refusal.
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

// PublishResult is the stored result of a publication: the worker assignment it made, from the Parent the execution left to the
// continuation Session, and the row state the store stamped on each first row, in the order of Messages. The receipt keeps the
// assignment, so an identical publication sent again to the parent resolves to the session the execution moved to, and the claim of the
// execution stays bound to the first parent.
type PublishResult struct {
	Parent, Session string
	Annotations     []Annotation
}

// assignmentWire is the worker assignment inside a stored publication result
type assignmentWire struct {
	Parent  string `json:"parent"`
	Session string `json:"session_id"`
}

// publishWire is the wire shape of a PublishResult. Value is always null
type publishWire struct {
	Value       json.RawMessage `json:"value"`
	Assignment  json.RawMessage `json:"worker_assignment"`
	Annotations []Annotation    `json:"annotations"`
}

// MarshalJSON returns the result the store records for a publication: a null value, the worker assignment with its parent and
// session_id keys, and the annotations.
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

// UnmarshalJSON reads a stored publication result. A result whose worker assignment is not an object naming a parent and a session is
// a permanent store failure.
func (r *PublishResult) UnmarshalJSON(data []byte) error {
	var wire publishWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return opUnreadable(OpCompressionPublish, err)
	}
	var assignment assignmentWire
	if len(wire.Assignment) == 0 || wire.Assignment[0] != '{' {
		return opUnreadable(OpCompressionPublish, errors.New("the worker assignment is not an object"))
	}
	if err := json.Unmarshal(wire.Assignment, &assignment); err != nil {
		return opUnreadable(OpCompressionPublish, err)
	}
	if assignment.Parent == "" || assignment.Session == "" {
		return opUnreadable(OpCompressionPublish, errors.New("the worker assignment lacks its parent or its session"))
	}
	if wire.Annotations == nil {
		return opUnreadable(OpCompressionPublish, errors.New("the annotations key is missing"))
	}
	*r = PublishResult{Parent: assignment.Parent, Session: assignment.Session, Annotations: wire.Annotations}
	return nil
}

// CompressionAppend is the payload of an append under the summary lock and the turn lease: the rows, the two holders and the lease time
// of the turn lease. Its payload always has all four keys. The store refuses rows past MaxBatch or with a role other than user,
// assistant, system or tool, a holder that is not identity text and a lease time outside 0.1 to 3600 seconds as invalid_params.
type CompressionAppend struct {
	Messages []*sessionsv1.Message
	// Holder is the summary lock holder the rows are written under, and Lease the turn lease holder. Nil sends null
	Holder, Lease *string
	// TTL is the lease time of the turn lease in seconds
	TTL float64
}

// Payload returns the four keys of the append. A message with no protojson form is an invalid_params refusal.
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

// CompactTranscript runs compression.archive with the nine keys of compaction: the owner's in-place compaction of the session inside
// the receipt. It answers the active row count after it and the row state of each replacement message. A summary lock another holder
// took is fault.ErrCompressionInProgress, and a held row rewritten since the compaction read it is fault.ErrHeldRowRewritten. Either
// commits nothing.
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

// PublishCompressionChild runs compression.publish with the fourteen keys of publication. In one transaction the owner's publication
// renews and checks the summary lock, closes the parent, makes the continuation with its first rows, moves the goal, heartbeat and loop
// state of the parent onto it, gives it the turn generation of the execution, moves the execution onto it, and extends the lineage of
// the started or unknown admissions that end at the parent. A lost lock is fault.ErrCompressionBusy and a parent the publication can't
// close is fault.ErrCompressionPublishRefused, and either commits nothing.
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

// AppendCompressionTranscript runs compression.append with the four keys of the append: the transcript append under the summary lock
// and the turn lease. A lost turn lease is fault.ErrTurnLeaseLost, another holder's live summary lock is fault.ErrCompressionInProgress
// or fault.ErrCompressionBusy, and a session a summary closed is a *fault.CompressionClosed. A stale lock or lease of a process that is
// gone is reclaimed inside the append guard. It answers like AppendTranscript.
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
		return AppendResult{}, opUnreadable(OpCompressionAppend, errors.New("the count or the annotations are missing"))
	}
	return AppendResult{Count: *wire.Count, Annotations: *wire.Annotations}, nil
}

// opNullableMessages returns nil for a nil list, so the payload sends null, and the wire form of any other list
func opNullableMessages(messages []*sessionsv1.Message) (any, error) {
	if messages == nil {
		return nil, nil
	}
	return opMessages(messages)
}

// opStoredMessages decodes stored rows into messages. A row with a field the message model lacks, or with a value of the wrong type,
// fails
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

// opObject returns nil for a nil map, so the payload sends null, and the map otherwise
func opObject(object map[string]any) any {
	if object == nil {
		return nil
	}
	return object
}
