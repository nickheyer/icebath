package workers

import (
	"context"
	"encoding/json"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Ident identifies a single receipt coordinate on an execution stream.
type Ident struct {
	Epoch      authority.Epoch
	Execution  string
	Session    string
	Generation authority.Generation
	Sequence   int64
}

// Check returns nil if Sequence is at least 1, or invalid_params otherwise.
func (i Ident) Check() error {
	if i.Sequence < 1 {
		return fault.Refuse(fault.ReasonInvalidParams, "sequence", "receipt sequence must be at least 1")
	}
	return nil
}

// Fence returns the epoch and turn generation for this receipt.
func (i Ident) Fence() authority.Fence {
	return authority.Fence{Epoch: i.Epoch, Generation: i.Generation}
}

// Encode serializes payload as a canonical JSON object string within MaxPayload UTF-8 bytes.
func Encode(payload any) (string, error) {
	text, err := authority.CanonicalObject(payload)
	if err != nil {
		return "", err
	}
	if len(text) > MaxPayload {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "payload exceeds 4 MiB limit")
	}
	return text, nil
}

// Digest computes the session-scoped receipt digest over operation and canonical JSON payload text.
func Digest(session, operation, encoded string) (string, error) {
	payload, err := jsonx.DecodeLoose([]byte(encoded))
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "payload is not valid JSON")
	}
	return authority.Fingerprint(session, map[string]any{"operation": operation, "payload": payload})
}

// AssignmentKey is the JSON field in a compression.publish receipt recording the parent-to-session move.
const AssignmentKey = "worker_assignment"

// Receipts provides read-only lookups on a receipt stream outside receipted writes.
type Receipts interface {
	// ClaimOrigin returns the initial session ID where the execution started, or session if unpublished.
	ClaimOrigin(ctx context.Context, execution, session string) (string, error)
	// PublicationTarget resolves the target session for a request, following a matching committed compression.publish receipt.
	PublicationTarget(ctx context.Context, at Ident, operation string, payload json.RawMessage) (string, error)
}
