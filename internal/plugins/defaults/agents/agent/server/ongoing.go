package server

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// ongoingEvery throttles consecutive live-session list updates.
const ongoingEvery = 200 * time.Millisecond

// ongoingRetry is the backoff before retrying after a store read error.
const ongoingRetry = 2 * time.Second

// ongoing tracks active live-session watcher streams.
type ongoing struct {
	mu      memlock.Lock
	streams map[chan struct{}]struct{}
}

// stir wakes all active live-session streams without blocking.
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

// followOngoing streams live session lists whenever local runs or store state change, retrying on transient store errors.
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
		// Coalesce rapid updates before emitting.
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

// runsAny reports whether any session in ids is active locally, or all sessions if ids is empty.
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
