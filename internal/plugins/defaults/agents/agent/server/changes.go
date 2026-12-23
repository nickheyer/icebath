package server

import (
	"context"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// changedIDs is the most item IDs one signal names. A signal that would name more tells the client to fetch the whole list.
const changedIDs = 256

// changes fans change signals out to the open Changes streams.
type changes struct {
	mu        sync.Mutex
	following map[*changeStream]struct{}
}

// changeStream is one open Changes stream: what it asked for and the signals it has not sent yet.
type changeStream struct {
	// Profile and topics the client asked for. Empty means every one.
	profile string
	topics  []string
	// Signals owed to the client, one per topic and profile, guarded by the hub's lock.
	owed []*agentv1.Change
	// Whole marks an owed signal that stands for the whole list, by position in owed.
	whole []bool
	wake  chan struct{}
}

// wants reports whether the stream asked for change.
func (s *changeStream) wants(change hooks.Change) bool {
	if s.profile != "" && change.Profile != "" && change.Profile != s.profile {
		return false
	}
	return len(s.topics) == 0 || slices.Contains(s.topics, change.Topic)
}

// owe adds change to what the stream owes, folding it into a signal already owed for the same topic and profile. Requires the hub's lock.
func (s *changeStream) owe(change hooks.Change) {
	at := slices.IndexFunc(s.owed, func(owed *agentv1.Change) bool {
		return owed.GetTopic() == change.Topic && owed.GetProfile() == change.Profile
	})
	if at < 0 {
		s.owed = append(s.owed, &agentv1.Change{Topic: change.Topic, Profile: change.Profile})
		s.whole = append(s.whole, false)
		at = len(s.owed) - 1
	}
	if s.whole[at] {
		return
	}
	owed := s.owed[at]
	named := false
	for _, id := range change.IDs {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		named = true
		if !slices.Contains(owed.Ids, id) {
			owed.Ids = append(owed.Ids, id)
		}
		// More IDs than a client should chase one by one stand for the whole list, so the rest need not be read.
		if len(owed.Ids) > changedIDs {
			break
		}
	}
	// A change that names nothing stands for the whole list too.
	if !named || len(owed.Ids) > changedIDs {
		owed.Ids, s.whole[at] = nil, true
	}
}

// raise queues change on every stream that asked for it and wakes them. It never waits on a client.
func (c *changes) raise(change hooks.Change) {
	change.Topic, change.Profile = strings.TrimSpace(change.Topic), strings.TrimSpace(change.Profile)
	if change.Topic == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for stream := range c.following {
		if !stream.wants(change) {
			continue
		}
		stream.owe(change)
		select {
		case stream.wake <- struct{}{}:
		default:
		}
	}
}

// open registers a stream and returns it with the function that removes it.
func (c *changes) open(profile string, topics []string) (*changeStream, func()) {
	stream := &changeStream{profile: profile, wake: make(chan struct{}, 1)}
	for _, topic := range topics {
		if topic = strings.ToLower(strings.TrimSpace(topic)); topic != "" && !slices.Contains(stream.topics, topic) {
			stream.topics = append(stream.topics, topic)
		}
	}
	c.mu.Lock()
	if c.following == nil {
		c.following = map[*changeStream]struct{}{}
	}
	c.following[stream] = struct{}{}
	c.mu.Unlock()
	return stream, func() {
		c.mu.Lock()
		delete(c.following, stream)
		c.mu.Unlock()
	}
}

// take returns and clears what the stream owes.
func (c *changes) take(stream *changeStream) []*agentv1.Change {
	c.mu.Lock()
	defer c.mu.Unlock()
	owed := stream.owed
	stream.owed, stream.whole = nil, nil
	return owed
}

// Signals connects the carrier features raise change signals on, so open Changes streams hear them until the agent closes.
func (a *Agent) Signals(carrier *hooks.Changes) {
	a.contract.carrier.Store(carrier)
	if carrier != nil {
		context.AfterFunc(a.ctx, carrier.Listen(a.Signal))
	}
}

// Signal tells every open Changes stream that asked for it about change.
func (a *Agent) Signal(change hooks.Change) {
	a.contract.changes.raise(change)
}

// raise sends a change the agent itself learned of to every listener of the carrier, its own streams included. Without a carrier
// only its own streams hear it.
func (a *Agent) raise(change hooks.Change) {
	carrier := a.contract.carrier.Load()
	if carrier == nil {
		a.Signal(change)
		return
	}
	carrier.Raise(change)
}

// FollowChanges sends an opening mark and then every change signal for profile and topics until ctx ends. Signals for one topic and
// profile that pile up while the client is slow reach it as one.
func (a *Agent) FollowChanges(ctx context.Context, profile string, topics []string, send func(*agentv1.Change) error) error {
	stream, done := a.contract.changes.open(profile, topics)
	defer done()
	// The mark is sent after registering, so a list the client fetches once it arrives is covered by every later signal.
	if err := send(&agentv1.Change{}); err != nil {
		return err
	}
	var sent uint64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case <-stream.wake:
			for _, change := range a.contract.changes.take(stream) {
				sent++
				change.Sequence = sent
				if err := send(change); err != nil {
					return err
				}
			}
		}
	}
}
