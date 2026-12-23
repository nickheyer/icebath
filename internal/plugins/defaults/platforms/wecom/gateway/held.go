package gateway

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// heldMost caps the inbound messages held for the next connection, dropping the oldest past that limit.
const heldMost = 64

// keptMessage is an inbound message held across connections, with its arrival position.
type keptMessage struct {
	Arrival int64           `json:"arrival"`
	Message gateway.Message `json:"message"`
}

// heldPath returns the file storing buffered WeCom messages across reconnects or restarts.
func (b *bot) heldPath() string {
	return filepath.Join(b.link.Folder(), "held.json")
}

// Holding reports whether buffered inbound messages are waiting for their gather window to finish.
func (b *bot) Holding() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.gathering) > 0
}

// deliver hands a buffered message to the gateway, or saves it to held.json for the connection after this one (deliverAll).
func (b *bot) deliver(waiting *gathered) {
	b.deliverAll([]*gathered{waiting})
}

// deliverAll hands buffered messages to the gateway in order while the connection is open and its link is online. Otherwise it saves them
// to held.json: a connection that closed or lost its link cannot answer them, so the connection after it hands them over once the
// gateway has admitted it.
func (b *bot) deliverAll(waiting []*gathered) {
	if len(waiting) == 0 {
		return
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if !closed && b.link.Context().Err() == nil && b.link.Online() {
		for _, each := range waiting {
			b.link.Receive(each.message)
		}
		return
	}
	// A timer and Close may hold messages at the same moment, so read and rewrite held.json under one lock.
	b.keeping.Lock()
	defer b.keeping.Unlock()
	kept := b.keptMessages()
	for _, each := range waiting {
		kept = append(kept, keptMessage{Arrival: each.arrival, Message: each.message})
	}
	slices.SortStableFunc(kept, func(x, y keptMessage) int { return cmp.Compare(x.Arrival, y.Arrival) })
	if over := len(kept) - heldMost; over > 0 {
		b.link.Log().Warn().Int("dropped", over).Msg("Too many held WeCom messages, dropping the oldest")
		kept = kept[over:]
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(b.heldPath(), data, 0o600)
	}
	if err != nil {
		b.link.Log().Warn().Err(err).Int("messages", len(waiting)).Msg("Failed to hold WeCom messages for the next connection")
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Holding WeCom messages until the bot connects again")
}

// keptMessages reads the inbound messages held by an earlier connection.
func (b *bot) keptMessages() []keptMessage {
	data, err := os.ReadFile(b.heldPath())
	if err != nil {
		return nil
	}
	var kept []keptMessage
	if err := json.Unmarshal(data, &kept); err != nil {
		b.link.Log().Warn().Err(err).Msg("Discarding unreadable held WeCom messages")
		return nil
	}
	return kept
}

// redispatch delivers messages held by an earlier connection in arrival order before listening starts.
func (b *bot) redispatch() {
	b.keeping.Lock()
	kept := b.keptMessages()
	if err := os.Remove(b.heldPath()); err != nil && !os.IsNotExist(err) {
		b.link.Log().Warn().Err(err).Msg("Failed to clear held WeCom messages")
	}
	b.keeping.Unlock()
	if len(kept) == 0 {
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Redispatching held WeCom messages")
	b.mu.Lock()
	b.arrivals = max(b.arrivals, kept[len(kept)-1].Arrival)
	b.mu.Unlock()
	for _, each := range kept {
		b.link.Receive(each.Message)
	}
}

// flush marks the bot closed, stops gather timers, and delivers or persists all buffered messages in arrival order.
func (b *bot) flush() {
	b.mu.Lock()
	b.closed = true
	waiting := slices.Collect(maps.Values(b.gathering))
	clear(b.gathering)
	b.mu.Unlock()
	slices.SortFunc(waiting, func(x, y *gathered) int { return cmp.Compare(x.arrival, y.arrival) })
	for _, each := range waiting {
		each.timer.Stop()
	}
	b.deliverAll(waiting)
}
