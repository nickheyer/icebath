package server

import (
	"context"
	"crypto/rand"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Limits of the event replay buffers: events and bytes one session retains, bytes the process retains, and sessions that retain any.
const (
	replayEvents       = 512
	replayBytes        = 4 << 20
	replayProcessBytes = 64 << 20
	replaySessions     = 64
)

// sequencer retains the recent events of live runs so a reconnecting client catches up from a sequence cursor instead of reloading the
// session. One lock guards every buffer and counter, which keeps the per-session and process-wide limits consistent. It is a leaf lock:
// publish takes it while holding r.mu, and nothing is locked under it.
type sequencer struct {
	mu sync.Mutex
	// Buffers that hold events, oldest first. The oldest gives up events first when a process-wide limit is reached.
	rings []*replayRing
	bytes int64
}

// replayRing numbers the events of one run and retains the newest of them in a circular buffer.
type replayRing struct {
	// Token naming this numbering. A client holding another token drops its cursor.
	epoch string
	// Sequence number of the newest event, and the highest sequence number that is no longer retained.
	latest, evicted uint64
	slots           []replaySlot
	head, count     int
	bytes           int64
	// True while the buffer is listed in sequencer.rings.
	listed bool
}

// replaySlot is one retained event with its serialized size.
type replaySlot struct {
	event *agentv1.WatchResponse
	size  int
}

// stamp numbers event for r and retains a copy of it, returning the numbered event to hand to watchers. The caller holds r.mu.
// The copy shares the payload with event, so an event published to several runs keeps one sequence number per run.
func (h *sequencer) stamp(r *run, event *agentv1.WatchResponse) *agentv1.WatchResponse {
	size := proto.Size(event)
	h.mu.Lock()
	defer h.mu.Unlock()
	ring := r.sequence
	if ring == nil {
		ring = &replayRing{epoch: rand.Text()}
		r.sequence = ring
	}
	ring.latest++
	stamped := &agentv1.WatchResponse{Sequence: ring.latest, Event: event.GetEvent()}
	if size > replayBytes {
		// An event larger than a whole buffer is never retained, so cursors before it must reload.
		ring.evicted = ring.latest
		return stamped
	}
	if !ring.listed {
		ring.listed = true
		h.rings = append(h.rings, ring)
		for len(h.rings) > replaySessions {
			h.empty(h.rings[0])
		}
	}
	if ring.slots == nil {
		ring.slots = make([]replaySlot, replayEvents)
	}
	if ring.count == len(ring.slots) {
		h.evict(ring)
	}
	ring.slots[(ring.head+ring.count)%len(ring.slots)] = replaySlot{event: stamped, size: size}
	ring.count++
	ring.bytes += int64(size)
	h.bytes += int64(size)
	for ring.bytes > replayBytes {
		h.evict(ring)
	}
	for h.bytes > replayProcessBytes {
		oldest := slices.IndexFunc(h.rings, func(held *replayRing) bool { return held.count > 0 })
		if oldest < 0 {
			break
		}
		h.evict(h.rings[oldest])
	}
	return stamped
}

// evict drops the oldest retained event of ring and raises its truncation mark. The caller holds h.mu.
func (h *sequencer) evict(ring *replayRing) {
	if ring.count == 0 {
		return
	}
	slot := &ring.slots[ring.head]
	ring.evicted = max(ring.evicted, slot.event.GetSequence())
	ring.bytes -= int64(slot.size)
	h.bytes -= int64(slot.size)
	*slot = replaySlot{}
	ring.head = (ring.head + 1) % len(ring.slots)
	ring.count--
}

// empty frees every event ring retains and unlists it, keeping its numbering so later events continue the sequence and every cursor
// before them reloads. The caller holds h.mu.
func (h *sequencer) empty(ring *replayRing) {
	h.bytes -= ring.bytes
	ring.slots, ring.head, ring.count, ring.bytes = nil, 0, 0, 0
	ring.evicted = ring.latest
	if at := slices.Index(h.rings, ring); at >= 0 {
		h.rings = slices.Delete(h.rings, at, at+1)
	}
	ring.listed = false
}

// forget releases the events of a run that was torn down. The caller holds r.mu.
func (h *sequencer) forget(r *run) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.sequence != nil {
		h.empty(r.sequence)
	}
}

// replayCursor is the position a client reached on an earlier stream.
type replayCursor struct {
	sequence uint64
	epoch    string
	// True when a stream that already sent the stored session hands over to its live run, so the opening cursor must not ask the
	// client to drop what it holds.
	joining bool
}

// replayPage is what a run retains after a cursor.
type replayPage struct {
	events []*agentv1.WatchResponse
	// Sequence number of the newest event and the token naming the numbering, or zero values for a run that published nothing.
	latest uint64
	epoch  string
	// True if events after the cursor are missing, so the client must reload the session.
	truncated bool
}

// since returns the events r retains after cursor. A cursor from another numbering, or one ahead of the newest event, is truncated.
// The caller holds r.mu.
func (h *sequencer) since(r *run, cursor replayCursor) replayPage {
	h.mu.Lock()
	defer h.mu.Unlock()
	ring := r.sequence
	if ring == nil {
		return replayPage{truncated: cursor.sequence > 0}
	}
	page := replayPage{latest: ring.latest, epoch: ring.epoch}
	if cursor.epoch != "" && cursor.epoch != ring.epoch || cursor.sequence > ring.latest || cursor.sequence < ring.evicted {
		page.truncated = true
	}
	if page.truncated && cursor.epoch != "" && cursor.epoch != ring.epoch {
		return page
	}
	for i := range ring.count {
		slot := ring.slots[(ring.head+i)%len(ring.slots)]
		if slot.event.GetSequence() > cursor.sequence {
			page.events = append(page.events, slot.event)
		}
	}
	return page
}

// position returns the newest sequence number of r and its epoch token, opening the numbering when r has none. The caller holds r.mu.
func (h *sequencer) position(r *run) (uint64, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.sequence == nil {
		r.sequence = &replayRing{epoch: rand.Text()}
	}
	return r.sequence.latest, r.sequence.epoch
}

// stats reports how much the replay buffers hold.
func (h *sequencer) stats() *agentv1.EventStatsResponse {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := &agentv1.EventStatsResponse{Sessions: int32(len(h.rings)), Bytes: h.bytes, MaxPerSession: replayEvents,
		MaxBytesPerSession: replayBytes, MaxBytesProcess: replayProcessBytes}
	for _, ring := range h.rings {
		out.Events += int64(ring.count)
	}
	return out
}

// cursorEvent builds the event that opens every Watch stream.
func cursorEvent(sequence uint64, epoch string, resumed bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Cursor{Cursor: &agentv1.Cursor{Epoch: epoch, Sequence: sequence, Resumed: resumed}}}
}

// Events returns what the session's run retains after cursor together with the prompts still waiting for an answer, which the event
// sequence cannot carry. A session that is not active in this process reports no events and asks any cursor to reload.
func (a *Agent) Events(id string, cursor replayCursor) *agentv1.EventsResponse {
	r := a.here(id)
	if r == nil {
		return &agentv1.EventsResponse{Truncated: cursor.sequence > 0}
	}
	prompts := a.approvals.Pending(r.sessionID())
	r.mu.Lock()
	defer r.mu.Unlock()
	page := a.sequencer.since(r, cursor)
	out := &agentv1.EventsResponse{Events: page.events, Latest: page.latest, Truncated: page.truncated, Epoch: page.epoch, Busy: r.busy}
	if len(prompts) > 0 {
		out.Approvals = approvalsEvent(prompts).GetApprovals()
	}
	if r.questions != nil {
		out.Questions = questionsEvent(r.questions).GetQuestions()
	}
	return out
}

func (s *service) Events(ctx context.Context, request *agentv1.EventsRequest) (*agentv1.EventsResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	out := s.agent.Events(id, replayCursor{sequence: request.GetAfter(), epoch: request.GetEpoch()})
	out.Events = s.agent.wordedAll(ctx, out.GetEvents())
	return out, nil
}

func (s *service) EventStats(context.Context, *agentv1.EventStatsRequest) (*agentv1.EventStatsResponse, error) {
	return s.agent.sequencer.stats(), nil
}
