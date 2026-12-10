package export

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ShedImported sheds, in each session an import stored, the checkpoints of a provider's own compaction that the live replies keep below
// the newest live reply that keeps one under the same carrier key, as upstream prunes the shadowed checkpoints of an import's live rows
// once every row is in (_portability.py _import_session_row, _prune_shadowed_checkpoints). Rows the import kept out of the model context
// keep theirs, as in the donor, and the transports name which carriers keep checkpoints, since the store never reads a carrier. It returns
// how many rows it rewrote. A failure leaves the rows of that session as they came and is logged
func ShedImported(ctx context.Context, store sessions.Store, transports *transport.Registry, ids []string) int {
	if transports == nil {
		return 0
	}
	// carrying is the newest live reply that keeps a checkpoint under a key, and the registrant that sheds it
	type carrying struct {
		row     int64
		shedder transport.Shedder
		carrier []byte
	}
	rewritten := 0
	for _, id := range ids {
		messages, err := store.Messages(ctx, id, sessions.All)
		if err != nil {
			log.Warn().Str("session", id).Err(err).Msg("The imported session could not be read to drop the older checkpoints of its replies")
			continue
		}
		carriers := map[string]carrying{}
		for _, m := range messages {
			if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || m.GetCompacted() || m.GetRemoved() {
				continue
			}
			for key, carrier := range m.GetCarriers() {
				if held, ok := carriers[key]; ok && held.row >= m.GetId() {
					continue
				}
				if shedder := transports.Shedder(key, carrier); shedder != nil {
					carriers[key] = carrying{row: m.GetId(), shedder: shedder, carrier: carrier}
				}
			}
		}
		for key, held := range carriers {
			shed := func(old []byte) ([]byte, bool) { return held.shedder.Shed(key, held.carrier, old) }
			n, err := store.ShedCarriers(ctx, id, held.row, key, shed)
			if err != nil {
				log.Warn().Str("session", id).Err(err).Msg("The older checkpoints of the provider's compaction could not be dropped")
				continue
			}
			rewritten += n
		}
	}
	return rewritten
}
