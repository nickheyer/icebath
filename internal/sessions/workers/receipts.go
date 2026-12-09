package workers

import (
	"context"
	"encoding/json"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Ident is the coordinates of one receipt: the epoch the writing process runs under, the execution that writes, the session the write
// addresses, the turn generation the execution is fenced to, and the place of the receipt in the stream of the execution, from 1.
type Ident struct {
	Epoch      authority.Epoch
	Execution  string
	Session    string
	Generation authority.Generation
	Sequence   int64
}

// Check returns nil when the sequence is 1 or above, and an invalid_params refusal for sequence otherwise. Every receipted verb runs it
// before the store. The ids are not checked there, so an unknown or empty execution is not_found inside the transaction.
func (i Ident) Check() error {
	if i.Sequence < 1 {
		return fault.Refuse(fault.ReasonInvalidParams, "sequence", "a receipt sequence starts at 1")
	}
	return nil
}

// Fence returns the epoch and the turn generation the receipt carries.
func (i Ident) Fence() authority.Fence {
	return authority.Fence{Epoch: i.Epoch, Generation: i.Generation}
}

// Encode returns payload as the canonical text of a JSON object: the text the receipt digest covers and the text the operation decodes
// afresh on every attempt of the write, so row state a failed attempt stamped never reaches the next one. A payload that is not a JSON
// object or that holds a value JSON has no form for, and a text longer than MaxPayload bytes, are invalid_params refusals. The length
// counts UTF-8 bytes, with a lone surrogate in its three-byte form.
func Encode(payload any) (string, error) {
	text, err := authority.CanonicalObject(payload)
	if err != nil {
		return "", err
	}
	if len(text) > MaxPayload {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is larger than 4 MiB")
	}
	return text, nil
}

// Digest returns the receipt digest of an operation on session over encoded, the text Encode returned: the fingerprint targeted at
// session over {"operation": operation, "payload": encoded read back}. A receipt keeps it, and a resend at the same sequence replays only
// when its digest is the same. An absent key and a key that holds its default are two payloads, and so are an astral character and a
// split surrogate pair. Text that does not read back as JSON is an invalid_params refusal for payload.
func Digest(session, operation, encoded string) (string, error) {
	payload, err := jsonx.DecodeLoose([]byte(encoded))
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not JSON text")
	}
	return authority.Fingerprint(session, map[string]any{"operation": operation, "payload": payload})
}

// AssignmentKey is the key of a publication receipt that records a move: an object whose parent is the session the execution left and
// whose session_id is the continuation it moved to. A compression publication is the only operation that moves an execution, and the two
// receipt reads follow this record.
const AssignmentKey = "worker_assignment"

// Receipts holds the two reads the owner makes of a receipt stream before it serves a request, outside any receipted write. Neither read
// takes an epoch or writes.
type Receipts interface {
	// ClaimOrigin returns the session the claim of the execution is bound to: the parent that its publication receipt with the lowest
	// sequence records, and session unchanged when no receipt of the execution records a move. Nothing is checked, so an unknown or
	// empty execution id answers session. After two publications the claim stays on the session the execution started on
	ClaimOrigin(ctx context.Context, execution, session string) (string, error)
	// PublicationTarget returns the session a request at at addresses. An operation other than compression.publish answers at.Session
	// without reading. For a publication, operation and payload serve only the digest: when the receipt at at.Sequence has the digest
	// of this payload and records a move from at.Session, the check runs against the current session of the execution, and otherwise
	// against at.Session. The check refuses a missing execution as not_found, an execution of another session as permission_denied, and
	// a generation other than that of the row and of the session as stale_generation, in that order, and the session it ran against
	// is the answer. The digest covers the addressed session, so a publication resent to the session it moved the execution to is no
	// replay: it is checked against that session like any other request. The epoch of at is not read
	PublicationTarget(ctx context.Context, at Ident, operation string, payload json.RawMessage) (string, error)
}
