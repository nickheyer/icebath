package server

import (
	"context"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Shortest time between two lists of the sessions this process runs sent on one stream, so a burst of changes is told once
const ongoingEvery = 200 * time.Millisecond

// Streams of the sessions this process runs, each told when that list or a field of it may have changed
type ongoing struct {
	mu      sync.Mutex
	streams map[chan struct{}]struct{}
}

// Tells every stream of the sessions this process runs that the list may have changed; never blocks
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

// Sends the sessions this process runs, with what each is doing, at once and each time the list or a field of it changes, until the
// caller or icebath goes: the one place a window learns what runs here. Changes the store hears of from other processes, such as a title,
// are told too. Mine in each says whether the window asking may write that session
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
	sent := false
	tell := func() error {
		now := a.liveIn(ctx, "", window, own)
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
		case ids, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			if !a.runsAny(ids) {
				continue
			}
		}
		// A burst of changes is told once, after it settles a little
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

// Whether this process runs any of the sessions of the ids, true for none named, which a change of the whole store sends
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
