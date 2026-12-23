package sessions

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// earnsReceipts grants the store the Receipts capability because every composite mutation commits with its retry receipt.
func (*store) earnsReceipts() {}

// Persist executes a workers.PersistOperations handler on at.Execution's receipt stream and returns the stored JSON result.
// Payloads are hashed verbatim so raw and typed callers share receipts. Unknown operations, sequences < 1, or non-object/oversized
// payloads fail with invalid_params before accessing the store; stream fences run before operation payload validation.
// Operation writes, receipt storage, stream sequence advancement, and revision bump commit atomically. Contention and transient errors
// surface as fault.ErrContention and fault.ErrTransient; compression.publish precondition failures return fault.ErrCompressionPublishRefused.
func (e executions) Persist(ctx context.Context, at workers.Ident, operation string, payload json.RawMessage) (json.RawMessage, error) {
	if !slices.Contains(workers.PersistOperations(), operation) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "unknown persist operation")
	}
	return e.s.receipt(ctx, at, operation, payload, e.s.persistOps())
}

// persistOps returns the closed table of handlers keyed by workers.PersistOperations, combining non-overlapping sessionOps
// and compressionOps entries.
func (s *store) persistOps() map[string]operation {
	ops := s.sessionOps()
	maps.Copy(ops, s.compressionOps())
	return ops
}
