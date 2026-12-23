package sessions

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// bindings implements receipted binding management over session_receipts, session_receipt_segments, history_controls,
// api_bindings, api_conversations, and adoption keys under adoptedPrefix. Every write fences the epoch first and runs
// in one transaction (local verbs in local.go/adopted.go/lineage_root.go, API verbs in bindings_api.go, history verbs in bindings_history.go).
type bindings struct{ s *store }

// ReleaseHandedOff releases receipts if their current target row has been taken over by a chat lane in lanes
// (moving its session_key away from the receipt's route), migrating earlier segments to that lane's identity
// and deleting the receipt and adoption binding (via handoff_lineage.go).
func (b bindings) ReleaseHandedOff(ctx context.Context, epoch authority.Epoch, lanes []string) (map[string]authority.HandedOff, error) {
	var out map[string]authority.HandedOff
	var touched []string
	err := b.s.write(ctx, func(tx *sql.Tx) error {
		out, touched = nil, nil
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		moved, err := movedReceipts(ctx, tx, nil)
		if err != nil {
			return err
		}
		maps.DeleteFunc(moved, func(_ string, handed authority.HandedOff) bool { return !slices.Contains(lanes, handed.Source) })
		out, touched, err = handOff(ctx, tx, moved)
		return err
	})
	if err != nil {
		return nil, typed(err, "")
	}
	if len(touched) > 0 {
		b.s.changed(touched...)
	}
	return out, nil
}
