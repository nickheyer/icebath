package server

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

// service is SetupService over the first run of every profile host serves.
type service struct {
	host   *server.Server
	config *config.Config
	setup  *setup.Setup
	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	marked, reset, started server.Receipts[*setupv1.PlanResponse]
	proved                 server.Receipts[*setupv1.ProveResponse]
	blanked                server.Receipts[*setupv1.BlankResponse]
	skipped                server.Receipts[*setupv1.SkipResponse]
}

// scoped joins the profile a request acts for and the objects it names into the scope its request ID is kept under.
func scoped(profile string, named ...string) string {
	return strings.Join(append([]string{profile}, named...), "\x00")
}

// lasting returns ctx without its cancellation when the request carries a request ID, so a request whose caller went away still
// finishes what it started and a repeat of it reads the answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register adds SetupService to host.
func Register(host *server.Server, cfg *config.Config, st *setup.Setup) {
	host.Register(&service{host: host, config: cfg, setup: st})
}

// Mount serves SetupService on services.
func (s *service) Mount(services *connect.Server) {
	setupv1connect.RegisterSetupServiceHandler(services, s)
}

// Guards keeps the two calls that rewrite a profile's settings, a reset and the blank slate, to the user of an icebath client, as
// ConfigService keeps every settings write.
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

// Plan returns the steps the caller may see, the saved progress, and what the run shows next after the step the request stands on.
func (s *service) Plan(ctx context.Context, request *setupv1.PlanRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	steps, progress := s.setup.Standing(ctx, cfg, caller)
	return answer(steps, progress, caller, request.GetAfter()), nil
}

// Mark records one action of the run.
func (s *service) Mark(ctx context.Context, request *setupv1.MarkRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	action, ok := markAction(request.GetAction())
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the setup action to record, such as MARK_ACTION_VIEW.")
	}
	id := request.GetRequestId()
	return s.marked.Once(ctx, scoped(cfg.Profile(), action, request.GetAbout()), id, func() (*setupv1.PlanResponse, error) {
		ctx := lasting(ctx, id)
		caller := callerOf(ctx)
		steps, progress, err := s.setup.Mark(ctx, cfg, caller, action, request.GetAbout())
		if err != nil {
			return nil, refuse(err, connect.CodeInvalidArgument)
		}
		return answer(steps, progress, caller, ""), nil
	})
}

// Prove runs a step's live check.
func (s *service) Prove(ctx context.Context, request *setupv1.ProveRequest) (*setupv1.ProveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.proved.Once(ctx, scoped(cfg.Profile(), request.GetStep()), id, func() (*setupv1.ProveResponse, error) {
		ctx := lasting(ctx, id)
		proof, err := s.setup.Prove(ctx, cfg, callerOf(ctx), request.GetStep())
		if err != nil {
			return nil, refuse(err, connect.CodeFailedPrecondition)
		}
		return &setupv1.ProveResponse{Worked: proof.Worked, Said: proof.Said}, nil
	})
}

// Reset restores default settings and starts the run over.
func (s *service) Reset(ctx context.Context, request *setupv1.ResetRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.reset.Once(ctx, scoped(cfg.Profile()), id, func() (*setupv1.PlanResponse, error) {
		ctx := lasting(ctx, id)
		caller := callerOf(ctx)
		said, backupPath, err := s.setup.Reset(ctx, cfg, caller)
		if err != nil {
			return nil, refuse(err, connect.CodeFailedPrecondition)
		}
		steps, progress := s.setup.Standing(ctx, cfg, caller)
		response := answer(steps, progress, caller, "")
		response.Said = said
		response.BackupPath = backupPath
		return response, nil
	})
}

// PreviewBlank lists what the blank slate would turn off.
func (s *service) PreviewBlank(ctx context.Context, request *setupv1.PreviewBlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.blankResponse(cfg, callerOf(ctx), "", ""), nil
}

// ApplyBlank turns off every optional feature the blank slate lists.
func (s *service) ApplyBlank(ctx context.Context, request *setupv1.ApplyBlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.blanked.Once(ctx, scoped(cfg.Profile()), id, func() (*setupv1.BlankResponse, error) {
		ctx := lasting(ctx, id)
		caller := callerOf(ctx)
		said, backupPath, err := s.setup.Blankout(ctx, cfg, caller)
		if err != nil {
			return nil, refuse(err, connect.CodeFailedPrecondition)
		}
		return s.blankResponse(cfg, caller, said, backupPath), nil
	})
}

// blankResponse lists every feature the blank slate turns off for cfg, with what an apply said and the copy of the settings file it made.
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

// State answers whether setup is due for the caller and what it needs from the person.
func (s *service) State(ctx context.Context, request *setupv1.StateRequest) (*setupv1.StateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	caller := callerOf(ctx)
	return stateOf(s.setup.State(ctx, cfg, caller), caller.Here, s.local(ctx)), nil
}

// Start begins or resumes the run a client drives.
func (s *service) Start(ctx context.Context, request *setupv1.StartRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.started.Once(ctx, scoped(cfg.Profile()), id, func() (*setupv1.PlanResponse, error) {
		ctx := lasting(ctx, id)
		caller := callerOf(ctx)
		steps, progress, resumed, err := s.setup.Start(ctx, cfg, caller, request.GetFreshLaunch(), request.GetRerun(), request.GetWay())
		if err != nil {
			return nil, refuse(err, connect.CodeInvalidArgument)
		}
		response := answer(steps, progress, caller, "")
		response.Resumed = resumed
		return response, nil
	})
}

// Skip ends the open run, skipping every step still waiting.
func (s *service) Skip(ctx context.Context, request *setupv1.SkipRequest) (*setupv1.SkipResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.skipped.Once(ctx, scoped(cfg.Profile()), id, func() (*setupv1.SkipResponse, error) {
		ctx := lasting(ctx, id)
		caller := callerOf(ctx)
		skipped, steps, progress, err := s.setup.Skip(ctx, cfg, caller)
		if err != nil {
			return nil, refuse(err, connect.CodeFailedPrecondition)
		}
		return &setupv1.SkipResponse{Skipped: skipped, Plan: answer(steps, progress, caller, "")}, nil
	})
}

// Watch sends the first-run state at once, then again whenever it changes. A run that ends in any window arrives as a message naming how
// it ended, even when the state looks the same as before.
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

// attentions maps what setup needs from the person to its protobuf value.
var attentions = map[setup.Attention]setupv1.Attention{
	setup.AttendNothing: setupv1.Attention_ATTENTION_UNSPECIFIED,
	setup.AttendStep:    setupv1.Attention_ATTENTION_STEP,
	setup.AttendRun:     setupv1.Attention_ATTENTION_RUN,
}

// stateOf converts a first-run answer into the protobuf response.
func stateOf(state setup.State, here, desktopLocal bool) *setupv1.StateResponse {
	return &setupv1.StateResponse{
		Profile:       state.Profile,
		Due:           state.Due,
		Ready:         state.Ready,
		DesktopLocal:  desktopLocal,
		Current:       state.Current,
		Way:           state.Way,
		Started:       firstrun.Stamp(state.Started),
		Finished:      firstrun.Stamp(state.Finished),
		Here:          here,
		Revision:      state.Revision,
		Attention:     attentions[state.Attention],
		AttentionStep: state.Alone,
	}
}

// answer builds the plan message for caller from the steps it may see and the saved progress: whether setup is due for the caller, the
// step the chosen mode starts with, the step after the one named after, and every mode with its words.
func answer(steps []firstrun.Step, progress firstrun.Progress, caller setup.Caller, after string) *setupv1.PlanResponse {
	plan := firstrun.Make(steps, progress)
	response := firstrun.Answer(plan, progress)
	response.Due = setup.Due(plan, progress, caller)
	response.Here = caller.Here
	response.WayStep = setup.WayStep(plan, plan.Way)
	response.Next = plan.Next(after)
	for _, way := range setup.Ways() {
		response.Ways = append(response.Ways, &setupv1.Way{Id: way.ID, Title: way.Title, About: way.About})
	}
	return response
}
