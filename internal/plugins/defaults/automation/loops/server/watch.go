package server

import (
	"context"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
)

// watchPoll is how often Watch reads the loops again while file notifications cannot be trusted to report a change.
const watchPoll = 3 * time.Second

// settle is how long Watch waits before it reads again a loops file that does not read and was written a moment ago: longer than the
// window in which fsx.Settled counts a file as still being written.
const settle = 3 * time.Second

// Watch sends the profile's loops and heartbeats at once, and again each time the List answer differs from the last one sent, until the
// client goes away. A write of the profile's loops file, by any icebath process, and a settings change wake it, and so does the next
// wakeup coming due, since a heartbeat's next time moves with the use of its session without the file changing.
// A loops file that does not read refuses the stream at its start, as List does, unless it was written a moment ago. A file written a
// moment ago may be caught half written by a program that does not replace it in one step, so it is read again once it settles. Once
// the stream runs, a file that stays unreadable sends the entries last read with the problem, until it reads again.
func (s *service) Watch(ctx context.Context, request *loopsv1.ListRequest, stream loopsv1connect.LoopsServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	path := s.loops.storeOf(cfg).path()
	watch := fsx.NewWatch(path)
	defer watch.Close()
	settings := make(chan struct{}, 1)
	stop := s.config.Follow(func() {
		select {
		case settings <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *loopsv1.ListResponse
	for {
		entries, err := s.loops.List(ctx, cfg)
		_, settled := fsx.Settled(path)
		var response *loopsv1.ListResponse
		var wait time.Duration
		switch {
		case err == nil:
			response = &loopsv1.ListResponse{}
			for _, entry := range entries {
				response.Loops = append(response.Loops, loopOf(entry))
				// A wakeup already due waits for its session to be idle, and its start writes the file, so only a coming one sets a timer.
				if left := time.Until(entry.Next()); left > 0 && (wait == 0 || left+time.Second < wait) {
					wait = left + time.Second
				}
			}
		case !settled:
			wait = settle
		case last == nil:
			return unread(err)
		default:
			response = &loopsv1.ListResponse{Loops: last.GetLoops(), Problem: err.Error()}
		}
		if response != nil && (last == nil || !proto.Equal(response, last)) {
			if err := stream.Send(response); err != nil {
				return err
			}
			last = response
		}
		if !watch.Trusted() && (wait == 0 || watchPoll < wait) {
			wait = watchPoll
		}
		var timer *time.Timer
		var due <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-settings:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}
