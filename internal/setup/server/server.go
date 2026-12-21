package server

import (
	"cmp"
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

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

// Guards restricts profile-wide settings rewrites to user-authorized callers.
func (s *service) Guards() map[string]string {
	return map[string]string{
		setupv1connect.SetupServiceResetProcedure:      server.CanLower,
		setupv1connect.SetupServiceApplyBlankProcedure: server.CanLower,
	}
}

// DesktopConnected starts the first-run work for the launch profile when a window proves it is the desktop app on this machine,
// and wakes any open Watch stream for that window.
func (s *service) DesktopConnected(_ context.Context, window string) {
	s.setup.Desktop()
	s.setup.NotifyDesktop(window)
}

func (s *service) Plan(ctx context.Context, request *setupv1.PlanRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	steps, progress := s.setup.Standing(ctx, cfg, caller)
	return answer(steps, progress, caller), nil
}

func (s *service) Mark(ctx context.Context, request *setupv1.MarkRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	action, ok := markAction(request.GetAction())
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Unknown setup action.")
	}
	caller := callerOf(ctx)
	steps, progress, err := s.setup.Mark(ctx, cfg, caller, action, request.GetAbout())
	if err != nil {
		return nil, refuse(err, connect.CodeInvalidArgument)
	}
	return answer(steps, progress, caller), nil
}

func (s *service) Prove(ctx context.Context, request *setupv1.ProveRequest) (*setupv1.ProveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	proof, err := s.setup.Prove(ctx, cfg, callerOf(ctx), request.GetStep())
	if err != nil {
		return nil, refuse(err, connect.CodeFailedPrecondition)
	}
	return &setupv1.ProveResponse{Worked: proof.Worked, Said: proof.Said}, nil
}

func (s *service) Reset(ctx context.Context, request *setupv1.ResetRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	said, backupPath, err := s.setup.Reset(ctx, cfg, caller)
	if err != nil {
		return nil, refuse(err, connect.CodeFailedPrecondition)
	}
	steps, progress := s.setup.Standing(ctx, cfg, caller)
	response := answer(steps, progress, caller)
	response.Said = said
	response.BackupPath = backupPath
	return response, nil
}

func (s *service) PreviewBlank(ctx context.Context, request *setupv1.PreviewBlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.blankResponse(cfg, callerOf(ctx), "", ""), nil
}

func (s *service) ApplyBlank(ctx context.Context, request *setupv1.ApplyBlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	said, backupPath, err := s.setup.Blankout(ctx, cfg, caller)
	if err != nil {
		return nil, refuse(err, connect.CodeFailedPrecondition)
	}
	return s.blankResponse(cfg, caller, said, backupPath), nil
}

func (s *service) blankResponse(cfg *config.Config, caller setup.Caller, said, backupPath string) *setupv1.BlankResponse {
	response := &setupv1.BlankResponse{Said: said, Here: caller.Here, BackupPath: backupPath}
	for _, blank := range s.setup.Blanks(cfg) {
		response.Blanks = append(response.Blanks, &setupv1.Blanked{
			Id:      cmp.Or(blank.ID, blank.Key),
			Key:     blank.Key,
			Title:   blank.Title,
			Said:    blank.Said,
			Already: blank.Held(cfg),
		})
	}
	return response
}

func (s *service) State(ctx context.Context, request *setupv1.StateRequest) (*setupv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	return stateOf(s.setup.State(ctx, cfg, caller), caller.Here, s.local(ctx)), nil
}

func (s *service) Start(ctx context.Context, request *setupv1.StartRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	steps, progress, resumed, err := s.setup.Start(ctx, cfg, caller, request.GetFreshLaunch(), request.GetRerun(), request.GetWay())
	if err != nil {
		return nil, refuse(err, connect.CodeInvalidArgument)
	}
	response := answer(steps, progress, caller)
	response.Resumed = resumed
	return response, nil
}

func (s *service) Skip(ctx context.Context, request *setupv1.SkipRequest) (*setupv1.SkipResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	skipped, steps, progress, err := s.setup.Skip(ctx, cfg, caller)
	if err != nil {
		return nil, refuse(err, connect.CodeFailedPrecondition)
	}
	return &setupv1.SkipResponse{Skipped: skipped, Plan: answer(steps, progress, caller)}, nil
}

// Watch sends the first-run state now, then again whenever it changes. A run that ends in any window arrives as a message naming how it
// ended, even when the state looks the same as before.
func (s *service) Watch(ctx context.Context, request *setupv1.WatchRequest, out setupv1connect.SetupServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	caller := callerOf(ctx)
	stopWatch := s.setup.Watching(cfg.Profile(), caller.Window)
	defer stopWatch()
	wake := make(chan struct{}, 1)
	var mu sync.Mutex
	var endings []string
	stop := s.setup.Listen(func(change setup.Change) {
		if change.Window != "" && change.Window != caller.Window {
			return
		}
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
		state := stateOf(s.setup.State(ctx, cfg, caller), caller.Here, s.local(ctx))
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

// callerOf returns the locality and calling window extracted from ctx.
func callerOf(ctx context.Context) setup.Caller {
	return setup.Caller{Here: server.Here(ctx), Window: server.WindowID(ctx)}
}

// refuse maps a setup error to a Connect error, translating host-only refusals to PermissionDenied.
func refuse(err error, fallback connect.Code) error {
	if refused, ok := errors.AsType[*connect.Error](err); ok {
		return refused
	}
	if errors.Is(err, setup.ErrHostOnly) {
		return server.Refuse(connect.CodePermissionDenied, err)
	}
	return server.Refuse(fallback, err)
}

// markAction translates the protobuf MarkAction enum into an internal setup mark constant.
func markAction(action setupv1.MarkAction) (string, bool) {
	switch action {
	case setupv1.MarkAction_MARK_ACTION_VIEW:
		return setup.MarkView, true
	case setupv1.MarkAction_MARK_ACTION_SKIP:
		return setup.MarkSkip, true
	case setupv1.MarkAction_MARK_ACTION_UNSKIP:
		return setup.MarkUnskip, true
	case setupv1.MarkAction_MARK_ACTION_GONE:
		return setup.MarkGone, true
	case setupv1.MarkAction_MARK_ACTION_WAY:
		return setup.MarkWay, true
	case setupv1.MarkAction_MARK_ACTION_FINISH:
		return setup.MarkFinish, true
	case setupv1.MarkAction_MARK_ACTION_AGAIN:
		return setup.MarkAgain, true
	case setupv1.MarkAction_MARK_ACTION_OFFERED:
		return setup.MarkOffered, true
	}
	return "", false
}

// local reports whether the calling window proved it is the desktop app on this machine.
func (s *service) local(ctx context.Context) bool {
	return s.host != nil && s.host.Windows != nil && s.host.Windows.DesktopLocal(server.WindowID(ctx))
}

// stateOf converts a first-run answer into the protobuf response.
func stateOf(state setup.State, here, desktopLocal bool) *setupv1.StateResponse {
	return &setupv1.StateResponse{
		Profile:      state.Profile,
		Due:          state.Due,
		Ready:        state.Ready,
		DesktopLocal: desktopLocal,
		Current:      state.Current,
		Way:          state.Way,
		Started:      firstrun.Stamp(state.Started),
		Finished:     firstrun.Stamp(state.Finished),
		Here:         here,
		Revision:     state.Revision,
	}
}

// answer builds the plan message for caller from the steps it may see and the saved progress.
func answer(steps []firstrun.Step, progress firstrun.Progress, caller setup.Caller) *setupv1.PlanResponse {
	plan := firstrun.Make(steps, progress)
	response := firstrun.Answer(plan, progress)
	response.Due = setup.Due(plan, progress, caller)
	response.Here = caller.Here
	return response
}
