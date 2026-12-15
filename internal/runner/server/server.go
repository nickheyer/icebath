package server

import (
	"context"
	"errors"
	"os"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
)

type service struct {
	config *config.Config
	runner *runner.Runner
}

func Register(host *server.Server, cfg *config.Config, rn *runner.Runner) {
	host.Register(&service{config: cfg, runner: rn})
}

func (s *service) Mount(services *connect.Server) {
	runnerv1connect.RegisterRunnerServiceHandler(services, s)
}

// Guards keeps stopping and restarting services to the user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		runnerv1connect.RunnerServiceControlProcedure: server.CanLower,
	}
}

func (s *service) List(ctx context.Context, request *runnerv1.ListRequest) (*runnerv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	for _, source := range s.runner.Sources() {
		titles[source.Name] = source.Title
	}
	response := &runnerv1.ListResponse{}
	for _, record := range s.runner.Live(cfg.Profile()) {
		response.Live = append(response.Live, run(record, titles))
	}
	for _, record := range s.runner.Recent(cfg.Profile()) {
		response.Recent = append(response.Recent, run(record, titles))
	}
	return response, nil
}

// run converts a runner.Record to its protobuf representation, including the full reply text.
func run(record runner.Record, titles map[string]string) *runnerv1.Run {
	out := &runnerv1.Run{Id: record.ID, Source: record.Source, SourceTitle: titles[record.Source], Title: record.Title,
		Session: record.Session, State: record.State, Started: timestamppb.New(record.Started), Failure: record.Reply.Failure,
		Reply: record.Reply.Text, Deliver: record.Deliver,
		Elsewhere: record.PID != 0 && record.PID != os.Getpid(), Attempt: int32(max(record.Attempt, 1))}
	if !record.Ended.IsZero() {
		out.Ended = timestamppb.New(record.Ended)
	}
	for _, sending := range record.Sent {
		sent := &runnerv1.Sending{Address: sending.Address, Tries: int32(sending.Tries), Error: sending.Err, Delivered: sending.Delivered,
			Id: sending.ID, Unknown: sending.Unknown, Held: sending.Held, Failure: sending.Failure}
		if !sending.Next.IsZero() {
			sent.Next = timestamppb.New(sending.Next)
		}
		out.Sent = append(out.Sent, sent)
	}
	return out
}

// stamped converts at to a protobuf Timestamp, or nil if zero.
func stamped(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// attempt converts a runner.Attempt to its protobuf representation.
func attempt(a runner.Attempt) *runnerv1.Attempt {
	return &runnerv1.Attempt{Id: a.ID, Kind: a.Kind, Run: a.Run, Source: a.Source, Origin: a.Origin, Title: a.Title,
		Number: int32(a.Number), Pid: int32(a.PID), Status: a.Status, Scheduled: stamped(a.Scheduled), Claimed: stamped(a.Claimed),
		Started: stamped(a.Started), Finished: stamped(a.Finished), Progress: stamped(a.Progress), Error: a.Error, Halt: a.Halt,
		Cause: a.Cause, Reason: a.Reason, Exited: a.Exited, Exit: int32(a.Exit), InputTokens: a.Input, OutputTokens: a.Output, Cost: a.Cost,
		Session: a.Session, Address: a.Address, Delivery: a.Delivery, Outcome: a.Outcome}
}

func (s *service) Attempts(ctx context.Context, request *runnerv1.AttemptsRequest) (*runnerv1.AttemptsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	query := runner.Query{Run: request.GetRun(), Source: request.GetSource(), Origin: request.GetOrigin(), Kind: request.GetKind(),
		Status: request.GetStatus(), Session: request.GetSession(), Limit: int(request.GetLimit()), Offset: int(request.GetOffset())}
	if request.GetBefore() != nil {
		query.Before = request.GetBefore().AsTime()
	}
	attempts, err := s.runner.Attempts(cfg, query)
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.AttemptsResponse{}
	for _, a := range attempts {
		response.Attempts = append(response.Attempts, attempt(a))
	}
	return response, nil
}

func (s *service) RunOf(ctx context.Context, request *runnerv1.RunOfRequest) (*runnerv1.RunOfResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, ok, err := s.runner.RunOf(ctx, cfg, request.GetSession())
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	if !ok {
		return &runnerv1.RunOfResponse{}, nil
	}
	return &runnerv1.RunOfResponse{Found: true, Attempt: attempt(found)}, nil
}

func (s *service) Runs(ctx context.Context, request *runnerv1.RunsRequest) (*runnerv1.RunsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	runs, err := s.runner.Runs(ctx, cfg, request.GetSource(), request.GetOrigin(), int(request.GetLimit()), int(request.GetOffset()))
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.RunsResponse{}
	for _, ran := range runs {
		response.Runs = append(response.Runs, &runnerv1.RunSession{Attempt: attempt(ran.Attempt), Session: ran.Session})
	}
	return response, nil
}

func (s *service) Deliveries(ctx context.Context, request *runnerv1.DeliveriesRequest) (*runnerv1.DeliveriesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	queued, err := s.runner.Deliveries(cfg, request.GetRun(), int(request.GetLimit()), request.GetStates()...)
	if err != nil {
		return nil, server.Refuse(connect.CodeUnavailable, err)
	}
	response := &runnerv1.DeliveriesResponse{}
	for _, q := range queued {
		response.Deliveries = append(response.Deliveries, &runnerv1.Queued{Id: q.ID, Run: q.Run, Source: q.Source, Origin: q.Origin,
			Title: q.Title, Address: q.Address, Failure: q.Failure, Keyed: q.Keyed, State: q.State, Tries: int32(q.Tries),
			Next: stamped(q.Next), Error: q.Err, Held: q.Held, Created: stamped(q.Created), Updated: stamped(q.Updated)})
	}
	return response, nil
}

func (s *service) Resend(ctx context.Context, request *runnerv1.ResendRequest) (*runnerv1.ResendResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	done, err := s.runner.Resend(cfg, request.GetId())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &runnerv1.ResendResponse{Done: done}, nil
}

func (s *service) Drop(ctx context.Context, request *runnerv1.DropRequest) (*runnerv1.DropResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	done, err := s.runner.Drop(cfg, request.GetId())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &runnerv1.DropResponse{Done: done}, nil
}

func (s *service) Cancel(ctx context.Context, request *runnerv1.CancelRequest) (*runnerv1.CancelResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	record, err := s.runner.StopRun(cfg.Profile(), request.GetId(), request.GetReason())
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	for _, source := range s.runner.Sources() {
		titles[source.Name] = source.Title
	}
	message := "The run is stopping."
	switch {
	case record.State == runner.Left:
		message = "Stop requested. The icebath process that ran it exited, so it is booked as stopped, with your reason, instead of resuming."
	case record.PID != 0 && record.PID != os.Getpid():
		message = "Stop requested. The icebath process running it stops it at its next check, within a few seconds."
	}
	return &runnerv1.CancelResponse{Message: message, Run: run(record, titles)}, nil
}

func (s *service) DeadTargets(ctx context.Context, request *runnerv1.DeadTargetsRequest) (*runnerv1.DeadTargetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.DeadTargetsResponse{}
	for _, dead := range s.runner.DeadTargets(cfg) {
		response.Targets = append(response.Targets, &runnerv1.DeadTarget{Key: dead.Key, Kind: dead.Kind, Chat: dead.Chat, Address: dead.Address,
			Reason: dead.Why, Marked: stamped(dead.Marked), Expires: stamped(dead.Expires())})
	}
	return response, nil
}

func (s *service) Revive(ctx context.Context, request *runnerv1.ReviveRequest) (*runnerv1.ReviveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	done, err := s.runner.Revive(cfg, request.GetTarget())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &runnerv1.ReviveResponse{Done: done}, nil
}

func (s *service) Targets(ctx context.Context, request *runnerv1.TargetsRequest) (*runnerv1.TargetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.TargetsResponse{}
	for _, target := range s.runner.Targets(cfg) {
		response.Targets = append(response.Targets, &runnerv1.Target{Kind: target.Kind, Title: target.Title, About: target.About, Rest: target.Rest})
	}
	return response, nil
}

func (s *service) Check(ctx context.Context, request *runnerv1.CheckRequest) (*runnerv1.CheckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &runnerv1.CheckResponse{}
	if err := s.runner.Check(cfg, request.GetAddresses()); err != nil {
		response.Problem = err.Error()
	}
	return response, nil
}

func (s *service) Services(ctx context.Context, _ *runnerv1.ServicesRequest) (*runnerv1.ServicesResponse, error) {
	response := &runnerv1.ServicesResponse{}
	for _, standing := range visibleStandings(ctx, s.runner.Services()) {
		response.Services = append(response.Services, serviceOf(standing))
	}
	return response, nil
}

func (s *service) Control(ctx context.Context, request *runnerv1.ControlRequest) (*runnerv1.ControlResponse, error) {
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		return nil, connect.NewError(connect.CodePermissionDenied, runner.HostOnly)
	}
	done, err := s.runner.Control(request.GetName(), request.GetVerb(), int(request.GetPid()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &runnerv1.ControlResponse{Done: done}, nil
}

// waitFor is the default service wait timeout, and waitMost is the maximum allowed limit.
const (
	waitFor  = time.Minute
	waitMost = 10 * time.Minute
)

func (s *service) Wait(ctx context.Context, request *runnerv1.WaitRequest) (*runnerv1.WaitResponse, error) {
	limit := waitFor
	if given := request.GetLimit(); given != nil && given.AsDuration() > 0 {
		limit = min(given.AsDuration(), waitMost)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var visible func([]runner.Standing) []runner.Standing
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		visible = func(standings []runner.Standing) []runner.Standing {
			return visibleStandings(ctx, standings)
		}
	}
	standings, met, err := s.runner.AwaitVisible(ctx, request.GetNames(), request.GetUntil(), request.GetAny(),
		int(request.GetPid()), visible)
	if err != nil {
		// A process that exited during the wait is a state the request met, while every other refusal names something the request got wrong.
		code := connect.CodeInvalidArgument
		if exited := (*runner.Exited)(nil); errors.As(err, &exited) {
			code = connect.CodeFailedPrecondition
		}
		return nil, server.Refuse(code, err)
	}
	response := &runnerv1.WaitResponse{Met: met}
	for _, standing := range standings {
		response.Services = append(response.Services, serviceOf(standing))
	}
	return response, nil
}

// visibleStandings filters service standings and their claimed profile lists to profiles reachable by ctx.
func visibleStandings(ctx context.Context, standings []runner.Standing) []runner.Standing {
	grant, ok := server.Granted(ctx)
	if !ok || grant.Scope == server.ScopeHost {
		return standings
	}
	return runner.Visible(standings, grant.Reaches)
}

// Unwell reports local services that are unhealthy (desired but not ready, or permanently stopped) for server health checks.
func (s *service) Unwell(ctx context.Context) []server.Problem {
	var out []server.Problem
	// Restrict profile-scoped callers to services claiming their profile, matching Services.
	for _, standing := range visibleStandings(ctx, s.runner.Here()) {
		if why := standing.Unwell(); why != "" {
			out = append(out, server.Problem{Name: standing.Name, Title: standing.Title, Why: why})
		}
	}
	return out
}

// serviceOf converts a runner.Standing to its protobuf representation.
func serviceOf(standing runner.Standing) *runnerv1.Service {
	out := &runnerv1.Service{Name: standing.Name, Title: standing.Title, About: standing.About, Pid: int32(standing.PID),
		Server: standing.Server, Elsewhere: standing.Elsewhere, Wanted: standing.Wanted, Held: standing.Held, Up: standing.Up,
		Since: timestamppb.New(standing.Since), Stopping: standing.Stopping, Late: standing.Late, Ready: standing.Ready,
		Unready: standing.Unready, Once: standing.Once, Gone: standing.Gone, Starts: int32(standing.Starts), Deaths: int32(standing.Deaths),
		Failing: int32(standing.Failing), Profiles: standing.Profiles, Said: standing.Said(), Unwell: standing.Unwell()}
	if standing.Limit > 0 {
		out.Limit = durationpb.New(standing.Limit)
	}
	if !standing.ReadySince.IsZero() {
		out.ReadySince = timestamppb.New(standing.ReadySince)
	}
	if !standing.Last.At.IsZero() {
		out.Last = &runnerv1.End{At: timestamppb.New(standing.Last.At), Ran: durationpb.New(standing.Last.Ran), Kind: standing.Last.Kind,
			Cause: standing.Last.Cause}
	}
	if !standing.Next.IsZero() {
		out.Next = timestamppb.New(standing.Next)
	}
	return out
}
