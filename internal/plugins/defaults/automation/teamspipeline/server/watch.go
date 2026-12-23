package server

import (
	"context"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
)

// watchPoll is how often Watch reads the pipeline again while file notifications cannot be trusted to report a change.
const watchPoll = 5 * time.Second

// Watch sends the pipeline's status and the jobs the request asks for at once, and again each time the answer differs from the last one
// sent, until the client goes away. A change of the state file or the Graph subscriptions, made by any icebath process, a background
// service of this process starting or stopping, and a settings change wake it.
func (s *service) Watch(ctx context.Context, request *teamspipelinev1.JobsRequest,
	stream teamspipelinev1connect.TeamsPipelineServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	watch := fsx.NewWatch(pipeline.Watched(cfg)...)
	defer watch.Close()
	settings := make(chan struct{}, 1)
	stop := s.config.Follow(func() {
		select {
		case settings <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *teamspipelinev1.WatchResponse
	for {
		moved := s.teams.Moved()
		jobs, err := jobsOf(cfg, request)
		if err != nil {
			return err
		}
		standing := s.teams.Standing(cfg)
		response := &teamspipelinev1.WatchResponse{Standing: Standing(standing), Jobs: jobs}
		if last == nil || !proto.Equal(response, last) {
			if err := stream.Send(response); err != nil {
				return err
			}
			last = response
		}
		// A subscription that expires turns into a warning with no file changing, so the stream also wakes when the next one does.
		var wait time.Duration
		for _, sub := range standing.Subscriptions {
			if left := time.Until(sub.Expires) + time.Second; left > time.Second && (wait == 0 || left < wait) {
				wait = left
			}
		}
		if !watch.Trusted() && (wait == 0 || watchPoll < wait) {
			wait = watchPoll
		}
		var timer *time.Timer
		var poll <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			poll = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-settings:
		case <-moved:
		case <-poll:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}
