package sessions

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// earnsReceipts gives the store the Receipts capability, because each composite change commits with its retry receipt
func (*store) earnsReceipts() {}

// Persist runs one operation of workers.PersistOperations on the receipt stream of at.Execution with the payload as sent, and answers the
// stored result, which is the shape the typed verb of the operation reads: {"value": ...} for most operations. The digest covers the
// payload as sent, so a receipt that a raw payload committed replays through the typed verb, and the other way round.
//
// An operation outside that table, such as child.reserve, which only ReserveChild runs, or a delegation operation, which only Ledger runs,
// is an invalid_params refusal for operation before the store, also under a stale epoch. So are the refusals the receipt transaction runs
// before the store: a sequence below 1, and a payload that is not a JSON object of at most workers.MaxPayload bytes. Then the receipt
// transaction runs in the order receipt (receipts.go) gives, so each operation checks its payload only after the fences and the replay of
// a committed receipt. The writes of the operation, its receipt, the new place of the stream and the move of the revision commit together
// or not at all: a write that failed, or whose process ended inside the transaction, left nothing behind, and its exact resend lands it
// once and answers every later resend with the same bytes. A compression.publish that its own preconditions refuse answers
// fault.ErrCompressionPublishRefused on at.Session. A lock wait the store gave up and a commit a disk error ended come back as the write
// ladder reports them, fault.ErrContention and fault.ErrTransient, which are the failures a stream sends again on its own
func (e executions) Persist(ctx context.Context, at workers.Ident, operation string, payload json.RawMessage) (json.RawMessage, error) {
	if !slices.Contains(workers.PersistOperations(), operation) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "the receipt stream persists no operation of this name")
	}
	return e.s.receipt(ctx, at, operation, payload, e.s.persistOps())
}

// persistOps returns the closed table Persist runs, keyed by exactly the names of workers.PersistOperations: the session family of
// sessionOps, which holds the usage, turn lease and finish operations, and the compression family of compressionOps, which holds the
// receipted reads, the writes that carry rows and turn.cleanup. The two families share no name, so neither replaces an operation of the
// other
func (s *store) persistOps() map[string]operation {
	ops := s.sessionOps()
	maps.Copy(ops, s.compressionOps())
	return ops
}
