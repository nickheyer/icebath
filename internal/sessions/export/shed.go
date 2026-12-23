package export

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ShedImported prunes shadowed provider compaction checkpoints from older live assistant replies
// in imported sessions, keeping checkpoints on the newest live reply and on non-active rows.
// Returns the number of rewritten rows; read/write errors are logged and skipped per session.
func ShedImported(ctx context.Context, store sessions.Store, transports *transport.Registry, ids []string) int {
	if transports == nil {
		return 0
	}
	// carrying tracks the newest live assistant reply holding a checkpoint for a carrier key.
	type carrying struct {
		row     int64
		shedder transport.Shedder
		carrier []byte
	}
	rewritten := 0
	for _, id := range ids {
		messages, err := store.Messages(ctx, id, sessions.All)
		if err != nil {
			log.Warn().Str("session", id).Err(err).Msg("Failed to read imported session to prune shadowed compaction checkpoints")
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
				log.Warn().Str("session", id).Err(err).Msg("Failed to prune shadowed provider compaction checkpoints")
				continue
			}
			rewritten += n
		}
	}
	return rewritten
}
