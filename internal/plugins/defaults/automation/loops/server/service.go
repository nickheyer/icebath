package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	loopsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	loops  *Loops
}

// Makes the loops, serves them to the screens, and gives them back for the runner host and the slash commands
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner) *Loops {
	loops := New(cfg, host)
	registry.Register(&service{config: cfg, loops: loops})
	return loops
}

func (s *service) Mount(services *connect.Server) {
	loopsv1connect.RegisterLoopsServiceHandler(services, s)
}

func refused(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func (s *service) List(ctx context.Context, request *loopsv1.ListRequest) (*loopsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entries, err := s.loops.List(ctx, cfg)
	if err != nil {
		return nil, err
	}
	response := &loopsv1.ListResponse{}
	for _, entry := range entries {
		out := &loopsv1.Loop{Session: entry.Session, Title: entry.Title, Kind: entry.Kind}
		if loop := entry.Loop; loop != nil {
			out.Prompt, out.State, out.Cadence, out.Runs, out.Until = loop.Prompt, loop.Status, loop.cadence(), int32(loop.Fired), loop.Until
			out.Times, out.Last, out.Reason, out.Running = int32(max(loop.Times, loop.MaxTicks)), stamp(loop.Last), loop.Reason, loop.Awaiting
			out.Writable = loop.Writable
			if loop.Status == active && !loop.Awaiting {
				out.Next = stamp(loop.Next)
			}
		}
		if beat := entry.Heartbeat; beat != nil {
			out.Prompt, out.State, out.Cadence, out.Runs = beat.Prompt, beat.Status, "after "+strs.Span(beat.Interval)+" of quiet", int32(beat.Count)
			out.Last, out.Running, out.Writable = stamp(beat.Last), beat.Awaiting, beat.Writable
		}
		response.Loops = append(response.Loops, out)
	}
	return response, nil
}

// Length of time typed for how often a loop or a heartbeat comes back, zero for none typed
func every(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, nil
	}
	length, ok := runner.Interval(text)
	if !ok {
		return 0, refused(fmt.Errorf("%s is not a length of time. Write one such as 5m or 1h.", text))
	}
	return length, nil
}

func (s *service) SetLoop(ctx context.Context, request *loopsv1.SetLoopRequest) (*loopsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	interval, err := every(request.GetEvery())
	if err != nil {
		return nil, err
	}
	said, err := s.loops.SetLoop(ctx, cfg, request.GetSession(), interval, request.GetPrompt(), int(request.GetTimes()), request.GetUntil())
	if err != nil {
		return nil, refused(err)
	}
	if err := s.loops.Writable(ctx, cfg, request.GetSession(), KindLoop, request.GetWritable()); err != nil {
		return nil, refused(err)
	}
	return &loopsv1.ChangeResponse{Message: said}, nil
}

func (s *service) SetHeartbeat(ctx context.Context, request *loopsv1.SetHeartbeatRequest) (*loopsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	interval, err := every(request.GetEvery())
	if err != nil {
		return nil, err
	}
	if interval == 0 {
		return nil, refused(errors.New("A heartbeat needs to say how long the session sits idle before it comes back, such as 10m."))
	}
	said, err := s.loops.SetHeartbeat(ctx, cfg, request.GetSession(), interval, request.GetPrompt())
	if err != nil {
		return nil, refused(err)
	}
	if err := s.loops.Writable(ctx, cfg, request.GetSession(), KindHeartbeat, request.GetWritable()); err != nil {
		return nil, refused(err)
	}
	return &loopsv1.ChangeResponse{Message: said}, nil
}

func (s *service) Pause(ctx context.Context, request *loopsv1.LoopRequest) (*loopsv1.ChangeResponse, error) {
	return s.change(ctx, request, verbPause)
}

func (s *service) Resume(ctx context.Context, request *loopsv1.LoopRequest) (*loopsv1.ChangeResponse, error) {
	return s.change(ctx, request, verbResume)
}

func (s *service) Stop(ctx context.Context, request *loopsv1.LoopRequest) (*loopsv1.ChangeResponse, error) {
	return s.change(ctx, request, verbStop)
}

// Pauses, resumes or stops the loop or the heartbeat of the request's session, what the session would be told of it
func (s *service) change(ctx context.Context, request *loopsv1.LoopRequest, verb string) (*loopsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if kind := request.GetKind(); kind != KindLoop && kind != KindHeartbeat {
		return nil, refused(errors.New("Give a loop or a heartbeat."))
	}
	said, err := s.loops.Control(ctx, cfg, request.GetSession(), request.GetKind(), verb)
	if err != nil {
		return nil, refused(err)
	}
	return &loopsv1.ChangeResponse{Message: said}, nil
}
