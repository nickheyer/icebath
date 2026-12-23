package gateway

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// heldMost caps the inbound messages held for the next connection; the oldest is dropped past it.
const heldMost = 64

// keptMessage is an inbound message held across connections, with its arrival position.
type keptMessage struct {
	Arrival int64           `json:"arrival"`
	Message gateway.Message `json:"message"`
}

// heldPath returns the file holding inbound messages Telegram already acknowledged that this bot has not dispatched yet.
func (b *bot) heldPath() string {
	return filepath.Join(b.link.Folder(), "held-"+strconv.FormatInt(b.id, 10)+".json")
}

// deliver hands a buffered message to the gateway, or holds it for the next connection when this one is closing: Telegram already
// acknowledged the update, so dropping it would lose the message silently.
func (b *bot) deliver(waiting *held) {
	b.deliverAll([]*held{waiting})
}

// deliverAll hands buffered messages to the gateway in order, or holds them all when the link is closing.
func (b *bot) deliverAll(waiting []*held) {
	if len(waiting) == 0 {
		return
	}
	if b.link.Context().Err() == nil {
		for _, each := range waiting {
			b.link.Receive(each.message)
		}
		return
	}
	// A timer and the closing flush may hold messages at the same moment, so the file is read and rewritten as one step.
	b.keeping.Lock()
	defer b.keeping.Unlock()
	kept := b.keptMessages()
	for _, each := range waiting {
		kept = append(kept, keptMessage{Arrival: each.arrival, Message: each.message})
	}
	slices.SortStableFunc(kept, func(x, y keptMessage) int { return cmp.Compare(x.Arrival, y.Arrival) })
	if over := len(kept) - heldMost; over > 0 {
		b.link.Log().Warn().Int("dropped", over).Msg("Too many held Telegram messages; dropping the oldest")
		kept = kept[over:]
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(b.heldPath(), data, 0o600)
	}
	if err != nil {
		b.link.Log().Warn().Err(err).Int("messages", len(waiting)).Msg("Failed to hold Telegram messages for the next connection")
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Holding Telegram messages until the bot connects again")
}

// keptMessages reads the inbound messages held by an earlier connection.
func (b *bot) keptMessages() []keptMessage {
	data, err := os.ReadFile(b.heldPath())
	if err != nil {
		return nil
	}
	var kept []keptMessage
	if err := json.Unmarshal(data, &kept); err != nil {
		b.link.Log().Warn().Err(err).Msg("Discarding an unreadable file of held Telegram messages")
		return nil
	}
	return kept
}

// redispatch hands the messages an earlier connection held to the gateway in arrival order, before this connection takes its first update.
func (b *bot) redispatch() {
	b.keeping.Lock()
	kept := b.keptMessages()
	if err := os.Remove(b.heldPath()); err != nil && !os.IsNotExist(err) {
		b.link.Log().Warn().Err(err).Msg("Failed to clear held Telegram messages")
	}
	b.keeping.Unlock()
	if len(kept) == 0 {
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Redispatching held Telegram messages")
	// Messages held from here on number after these, so a second close keeps them behind the ones redispatched now.
	b.mu.Lock()
	b.arrivals = max(b.arrivals, kept[len(kept)-1].Arrival)
	b.mu.Unlock()
	for _, each := range kept {
		b.link.Receive(each.Message)
	}
}

// Holding reports whether the bot buffers inbound messages it has not dispatched yet (albums, photo bursts, pastes, and texts waiting
// for media), which a process stop now would have to hold for the next start.
func (b *bot) Holding() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.held) > 0
}
