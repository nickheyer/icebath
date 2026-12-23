package gateway

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// heldMost caps the buffered frame batches held for the next connection, dropping the oldest past that limit.
const heldMost = 64

// keptFrames is a buffered batch of raw Yuanbao push frames held across connections, with its arrival position.
type keptFrames struct {
	Arrival int64    `json:"arrival"`
	Frames  [][]byte `json:"frames"`
}

// heldPath returns the file storing buffered Yuanbao frames across reconnects or restarts.
func (b *bot) heldPath() string {
	return filepath.Join(b.link.Folder(), "held.json")
}

// Holding reports whether buffered inbound frames are waiting for their gather window to finish.
func (b *bot) Holding() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.gathering) > 0
}

// deliver hands a buffered frame batch to arrived, or saves it to held.json for the connection after this one (deliverAll).
func (b *bot) deliver(waiting *gathered) {
	b.deliverAll([]*gathered{waiting})
}

// deliverAll hands buffered frame batches to arrived in order while the connection is open and its link is online. Otherwise it saves them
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
			b.arrived(each.frames)
		}
		return
	}
	// A timer and Close may hold frames at the same moment, so read and rewrite held.json under one lock.
	b.keeping.Lock()
	defer b.keeping.Unlock()
	kept := b.keptFrames()
	for _, each := range waiting {
		kept = append(kept, keptFrames{Arrival: each.arrival, Frames: each.frames})
	}
	slices.SortStableFunc(kept, func(x, y keptFrames) int { return cmp.Compare(x.Arrival, y.Arrival) })
	if over := len(kept) - heldMost; over > 0 {
		b.link.Log().Warn().Int("dropped", over).Msg("Too many held Yuanbao messages, dropping the oldest")
		kept = kept[over:]
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(b.heldPath(), data, 0o600)
	}
	if err != nil {
		b.link.Log().Warn().Err(err).Int("messages", len(waiting)).Msg("Failed to hold Yuanbao messages for the next connection")
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Holding Yuanbao messages until the bot connects again")
}

// keptFrames reads the frame batches held by an earlier connection.
func (b *bot) keptFrames() []keptFrames {
	data, err := os.ReadFile(b.heldPath())
	if err != nil {
		return nil
	}
	var kept []keptFrames
	if err := json.Unmarshal(data, &kept); err != nil {
		b.link.Log().Warn().Err(err).Msg("Discarding unreadable held Yuanbao messages")
		return nil
	}
	return kept
}

// redispatch delivers frame batches held by an earlier connection in arrival order before listening starts.
func (b *bot) redispatch() {
	b.keeping.Lock()
	kept := b.keptFrames()
	if err := os.Remove(b.heldPath()); err != nil && !os.IsNotExist(err) {
		b.link.Log().Warn().Err(err).Msg("Failed to clear held Yuanbao messages")
	}
	b.keeping.Unlock()
	if len(kept) == 0 {
		return
	}
	b.link.Log().Info().Int("messages", len(kept)).Msg("Redispatching held Yuanbao messages")
	b.mu.Lock()
	b.arrivals = max(b.arrivals, kept[len(kept)-1].Arrival)
	b.mu.Unlock()
	for _, each := range kept {
		b.arrived(each.Frames)
	}
}

// flush marks the bot closed, stops gather timers, and delivers or persists all buffered frame batches in arrival order.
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
