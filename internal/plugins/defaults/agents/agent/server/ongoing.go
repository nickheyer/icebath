package server

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// ongoingEvery is the minimum pause between two running session lists that one stream sends, so a burst of changes sends one list.
const ongoingEvery = 200 * time.Millisecond

// ongoingRetry is the pause before the running sessions are read again after the store could not be read.
const ongoingRetry = 2 * time.Second

// ongoing keeps the running session streams, each woken when the list or a field in it may have changed.
type ongoing struct {
	mu      memlock.Lock
	streams map[chan struct{}]struct{}
}

// stir wakes every running session stream, because the list may have changed. It never blocks.
func (a *Agent) stir() {
	a.ongoing.mu.Lock()
	defer a.ongoing.mu.Unlock()
	for wake := range a.ongoing.streams {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// followOngoing sends the running sessions, with each session's activity, immediately and each time the list or a field in it changes,
// until the caller or icebath stops: the one place a window learns what runs here. Changes that other processes make in the store, such as
// a title, are sent too. Mine in each says whether the window asking may write that session. A list read while the store can't be read is
// never sent (liveIn), so the window keeps the details it has, and the list is read again after a pause.
func (a *Agent) followOngoing(ctx context.Context, window string, own bool, send func([]*agentv1.LiveSession) error) error {
	wake := make(chan struct{}, 1)
	a.ongoing.mu.Lock()
	if a.ongoing.streams == nil {
		a.ongoing.streams = map[chan struct{}]struct{}{}
	}
	a.ongoing.streams[wake] = struct{}{}
	a.ongoing.mu.Unlock()
	defer func() {
		a.ongoing.mu.Lock()
		delete(a.ongoing.streams, wake)
		a.ongoing.mu.Unlock()
	}()
	var changes <-chan []string
	if store, err := a.store(); err == nil {
		feed, stop := store.Subscribe()
		defer stop()
		changes = feed
	}
	var last []*agentv1.LiveSession
	var retry <-chan time.Time
	sent := false
	tell := func() error {
		now, err := a.liveIn(ctx, "", window, own)
		if err != nil {
			retry = time.After(ongoingRetry)
			return nil
		}
		retry = nil
		if sent && slices.EqualFunc(now, last, func(x, y *agentv1.LiveSession) bool { return proto.Equal(x, y) }) {
			return nil
		}
		if err := send(now); err != nil {
			return err
		}
		last, sent = now, true
		return nil
	}
	if err := tell(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case <-wake:
		case <-retry:
		case ids, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			if !a.runsAny(ids) {
				continue
			}
		}
		// A burst of changes sends one list, after it settles a little
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(ongoingEvery):
		}
		if err := tell(); err != nil {
			return err
		}
	}
}

// runsAny reports whether this process runs a session with any of the ids. An empty list, which a change to the entire store sends, counts
// as true.
func (a *Agent) runsAny(ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range ids {
		if _, ok := a.runs[id]; ok {
			return true
		}
	}
	return false
}
