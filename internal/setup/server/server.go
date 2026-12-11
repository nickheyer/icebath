package server

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

type service struct {
	host   *server.Server
	config *config.Config
	setup  *setup.Setup
}

func Register(host *server.Server, cfg *config.Config, st *setup.Setup) {
	host.Register(&service{host: host, config: cfg, setup: st})
}

func (s *service) Mount(services *connect.Server) {
	setupv1connect.RegisterSetupServiceHandler(services, s)
}

// DesktopConnected starts the first-run work for the launch profile when a window proves it is the desktop app on this machine.
func (s *service) DesktopConnected(context.Context, string) {
	s.setup.Desktop()
}

func (s *service) Plan(ctx context.Context, request *setupv1.PlanRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return answer(s.setup.Standing(ctx, cfg)), nil
}

func (s *service) Mark(ctx context.Context, request *setupv1.MarkRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetMark() == setup.MarkReset {
		said, err := s.setup.Reset(ctx, cfg)
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		response := answer(s.setup.Standing(ctx, cfg))
		response.Said = said
		return response, nil
	}
	steps, progress, err := s.setup.Mark(ctx, cfg, request.GetMark(), request.GetAbout())
	if err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return answer(steps, progress), nil
}

func (s *service) Prove(ctx context.Context, request *setupv1.ProveRequest) (*setupv1.ProveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	proof, err := s.setup.Prove(ctx, cfg, request.GetStep())
	if err != nil && proof.Said == "" {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &setupv1.ProveResponse{Worked: proof.Worked, Said: proof.Said}, nil
}

func (s *service) Blank(ctx context.Context, request *setupv1.BlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &setupv1.BlankResponse{}
	if request.GetApply() {
		said, err := s.setup.Blankout(ctx, cfg)
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		response.Said = said
	}
	for _, blank := range s.setup.Blanks(cfg) {
		response.Blanks = append(response.Blanks, &setupv1.Blanked{Key: blank.Key, Title: blank.Title, Said: blank.Said,
			Already: blank.Held(cfg)})
	}
	return response, nil
}

func (s *service) State(ctx context.Context, request *setupv1.StateRequest) (*setupv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return stateOf(s.setup.State(ctx, cfg), s.local(ctx)), nil
}

func (s *service) Start(ctx context.Context, request *setupv1.StartRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	steps, progress, resumed, err := s.setup.Start(ctx, cfg, request.GetFreshLaunch(), request.GetRerun(), request.GetWay())
	if err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	response := answer(steps, progress)
	response.Resumed = resumed
	return response, nil
}

func (s *service) Skip(ctx context.Context, request *setupv1.SkipRequest) (*setupv1.SkipResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	skipped, steps, progress, err := s.setup.Skip(ctx, cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	plan := answer(steps, progress)
	return &setupv1.SkipResponse{Skipped: skipped, Steps: plan.Steps, Progress: plan.Progress}, nil
}

// Watch sends the first-run state now, then again whenever it changes. A run that ends in any window arrives as a message naming how it
// ended, even when the state looks the same as before.
func (s *service) Watch(ctx context.Context, request *setupv1.WatchRequest, out setupv1connect.SetupServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	var mu sync.Mutex
	var endings []string
	stop := s.setup.Listen(func(change setup.Change) {
		if change.Profile != "" && change.Profile != cfg.Profile() {
			return
		}
		if change.Ended != "" {
			mu.Lock()
			endings = append(endings, change.Ended)
			mu.Unlock()
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *setupv1.StateResponse
	for {
		state := stateOf(s.setup.State(ctx, cfg), s.local(ctx))
		mu.Lock()
		ended := endings
		endings = nil
		mu.Unlock()
		for _, reason := range ended {
			told := proto.CloneOf(state)
			told.Ended = reason
			if err := out.Send(told); err != nil {
				return err
			}
		}
		if len(ended) == 0 && !proto.Equal(state, last) {
			if err := out.Send(state); err != nil {
				return err
			}
		}
		last = state
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

// local reports whether the calling window proved it is the desktop app on this machine.
func (s *service) local(ctx context.Context) bool {
	return s.host.Windows.DesktopLocal(server.WindowID(ctx))
}

// stateOf converts a first-run answer into the protobuf response.
func stateOf(state setup.State, local bool) *setupv1.StateResponse {
	return &setupv1.StateResponse{Profile: state.Profile, Due: state.Due, Ready: state.Ready, Local: local, Current: state.Current,
		Way: state.Way, Started: stamp(state.Started), Finished: stamp(state.Finished)}
}

// stamp converts a time into a protobuf timestamp, nil when the time is zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// answer converts setup steps and progress into the protobuf response.
func answer(steps []firstrun.Step, progress firstrun.Progress) *setupv1.PlanResponse {
	response := &setupv1.PlanResponse{Progress: &setupv1.Progress{Way: progress.Way, At: progress.At, Skipped: progress.Skipped,
		Gone: progress.Gone, Proved: progress.Proved, Started: stamp(progress.Started), Finished: stamp(progress.Finished)}}
	for _, step := range steps {
		found := step.Found
		response.Steps = append(response.Steps, &setupv1.Step{Id: step.ID, Title: step.Title, About: step.About, Order: int32(step.Order),
			Needed: step.Needed, First: step.First, Ways: step.Ways, Setting: step.Setting, Area: step.Area, Slash: step.Slash,
			Here: step.Here, Proves: step.Proves, Found: &setupv1.Found{Done: found.Done, Lacks: found.Lacks, Absent: found.Absent,
				Said: found.Said, Offers: found.Offers}})
	}
	return response
}
