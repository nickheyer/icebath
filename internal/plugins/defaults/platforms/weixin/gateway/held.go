package gateway

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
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

// heldPath returns the file storing buffered WeChat messages across reconnects or restarts.
func (a *account) heldPath() string {
	return a.path("held.json")
}

// Holding reports whether buffered inbound messages are waiting for their gather window to finish.
func (a *account) Holding() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.gathering) > 0
}

// deliver hands a buffered message to the gateway, or saves it to held.json for the connection after this one (deliverAll).
func (a *account) deliver(waiting *gathered) {
	a.deliverAll([]*gathered{waiting})
}

// deliverAll hands buffered messages to the gateway in order while the connection is open and its link is online. Otherwise it saves them
// to held.json: a connection that closed or lost its link cannot answer them, so the connection after it hands them over once the
// gateway has admitted it.
func (a *account) deliverAll(waiting []*gathered) {
	if len(waiting) == 0 {
		return
	}
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if !closed && a.link.Context().Err() == nil && a.link.Online() {
		for _, each := range waiting {
			a.link.Receive(each.message)
		}
		return
	}
	// A timer and Close may hold messages at the same moment, so read and rewrite held.json under one lock.
	a.keeping.Lock()
	defer a.keeping.Unlock()
	kept := a.keptMessages()
	for _, each := range waiting {
		kept = append(kept, keptMessage{Arrival: each.arrival, Message: each.message})
	}
	slices.SortStableFunc(kept, func(x, y keptMessage) int { return cmp.Compare(x.Arrival, y.Arrival) })
	if over := len(kept) - heldMost; over > 0 {
		a.link.Log().Warn().Int("dropped", over).Msg("Too many held WeChat messages, dropping the oldest")
		kept = kept[over:]
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(a.heldPath(), data, 0o600)
	}
	if err != nil {
		a.link.Log().Warn().Err(err).Int("messages", len(waiting)).Msg("Failed to hold WeChat messages for the next connection")
		return
	}
	a.link.Log().Info().Int("messages", len(kept)).Msg("Holding WeChat messages until the account connects again")
}

// keptMessages reads the inbound messages held by an earlier connection.
func (a *account) keptMessages() []keptMessage {
	data, err := os.ReadFile(a.heldPath())
	if err != nil {
		return nil
	}
	var kept []keptMessage
	if err := json.Unmarshal(data, &kept); err != nil {
		a.link.Log().Warn().Err(err).Msg("Discarding unreadable held WeChat messages")
		return nil
	}
	return kept
}

// redispatch delivers messages held by an earlier connection in arrival order before polling starts.
func (a *account) redispatch() {
	a.keeping.Lock()
	kept := a.keptMessages()
	if err := os.Remove(a.heldPath()); err != nil && !os.IsNotExist(err) {
		a.link.Log().Warn().Err(err).Msg("Failed to clear held WeChat messages")
	}
	a.keeping.Unlock()
	if len(kept) == 0 {
		return
	}
	a.link.Log().Info().Int("messages", len(kept)).Msg("Redispatching held WeChat messages")
	a.mu.Lock()
	a.arrivals = max(a.arrivals, kept[len(kept)-1].Arrival)
	a.mu.Unlock()
	for _, each := range kept {
		a.link.Receive(each.Message)
	}
}

// flush marks the account closed, stops gather timers, and delivers or persists all buffered messages in arrival order.
func (a *account) flush() {
	a.mu.Lock()
	a.closed = true
	waiting := slices.Collect(maps.Values(a.gathering))
	clear(a.gathering)
	a.mu.Unlock()
	slices.SortFunc(waiting, func(x, y *gathered) int { return cmp.Compare(x.arrival, y.arrival) })
	for _, each := range waiting {
		each.timer.Stop()
	}
	a.deliverAll(waiting)
}
