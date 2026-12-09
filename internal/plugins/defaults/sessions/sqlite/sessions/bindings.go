package sessions

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// bindings is the facet of receipted bindings, over session_receipts with session_receipt_segments, history_controls, api_bindings,
// api_conversations and the adoption bindings under adoptedPrefix. A local session's row, its route and its frozen launch policy are
// reserved in one write, and the stored receipt is the session's identity: its routing entry names the current transcript, which a
// reset moves forward along the lineage the receipt keeps. Every write runs the epoch fence first in its transaction, and every verb
// is one transaction. The local verbs are in local.go, with the adoption arm in adopted.go and the lineage rule in lineage_root.go,
// the API verbs in bindings_api.go and the history verbs in bindings_history.go
type bindings struct{ s *store }

// ReleaseHandedOff hands off, in one write, every receipt whose current target row a chat lane among lanes now holds: the row carries a
// session key other than the receipt's route, so the receipt can never restore the conversation again. The earlier segments of each
// take the identity of the lane, the conversation title follows its head, and the receipt and its adoption binding are deleted. A
// receipt whose lineage does not read stays as it is. The scan and the hand-off are the two steps of handoff_lineage.go, which a stamp
// of a chat peer on a local conversation's session runs too (StampPeer)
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
