package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
)

type service struct {
	config *config.Config
	loops  *Loops
	// Answers of the SetLoop and SetHeartbeat requests that carried a request ID, so a request sent again gets the first answer
	setLoops, setBeats server.Receipts[*loopsv1.ChangeResponse]
}

// Register creates the Loops manager, registers its Connect service, and returns it. Stores is told about every change to a
// session's loop or heartbeat.
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner, stores *sessions.Registry) *Loops {
	loops := New(cfg, host, stores)
	registry.Register(&service{config: cfg, loops: loops})
	return loops
}

func (s *service) Mount(services *connect.Server) {
	loopsv1connect.RegisterLoopsServiceHandler(services, s)
}

// Guards keeps the folders a loop or heartbeat writes without asking to the user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		loopsv1connect.LoopsServiceSetWritableProcedure: server.CanLower,
	}
}

// Reads lists the calls that only read loops and heartbeats, which an agent process may make.
func (s *service) Reads() []string {
	return []string{loopsv1connect.LoopsServiceListProcedure, loopsv1connect.LoopsServiceWatchProcedure,
		loopsv1connect.LoopsServiceStatusProcedure}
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
		return nil, unread(err)
	}
	response := &loopsv1.ListResponse{}
	for _, entry := range entries {
		response.Loops = append(response.Loops, loopOf(entry))
	}
	return response, nil
}

// unread reports a profile's loops that cannot be read, such as a loops file that is not JSON, as FailedPrecondition, keeping the code
// of an error that has one.
func unread(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *loopsv1.LoopRequest) (*loopsv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if kind := request.GetKind(); kind != "" && kind != KindLoop && kind != KindHeartbeat {
		return nil, refused(errors.New("Specify loop, heartbeat, or neither to describe both."))
	}
	said, entries, err := s.loops.Status(ctx, cfg, request.GetSession(), request.GetKind())
	if err != nil {
		return nil, refused(err)
	}
	response := &loopsv1.StatusResponse{Message: said}
	for _, entry := range entries {
		response.Loops = append(response.Loops, loopOf(entry))
	}
	return response, nil
}

// loopOf converts a listed loop or heartbeat into its wire form.
func loopOf(entry Entry) *loopsv1.Loop {
	out := &loopsv1.Loop{Session: entry.Session, Title: entry.Title, Kind: entry.Kind, Next: stamp(entry.Next()), Deferred: entry.Deferred}
	if loop := entry.Loop; loop != nil {
		times, budget := loop.limit()
		out.Prompt, out.State, out.Cadence, out.Runs, out.Until = loop.Prompt, loop.Status, loop.cadence(), int32(loop.Fired), loop.Until
		out.Times, out.Budget, out.Last, out.Reason, out.Running = int32(times), budget, stamp(loop.Last), loop.Reason, loop.Awaiting
		out.Writable, out.Created, out.Mode, out.Quiet = loop.Writable, stamp(loop.Created), loop.Mode, loop.Quiet
		out.IntervalSeconds, out.DelaySeconds = loop.Interval.Seconds(), loop.Delay.Seconds()
		out.SetBy = setter(loop.By)
	}
	if beat := entry.Heartbeat; beat != nil {
		out.Prompt, out.State, out.Cadence, out.Runs = beat.Prompt, beat.Status, beat.cadence(), int32(beat.Count)
		out.Last, out.Running, out.Writable, out.Reason, out.Created = stamp(beat.Last), beat.Awaiting, beat.Writable, beat.Reason,
			stamp(beat.Created)
		out.IntervalSeconds, out.Quiet = beat.Interval.Seconds(), true
		out.SetBy = setter(beat.By)
	}
	out.Actions = actionsOf(out.GetState())
	return out
}

// Actions a client can offer for a loop or heartbeat, each named after the RPC that performs it.
const (
	ActionPause    = "pause"
	ActionResume   = "resume"
	ActionStop     = "stop"
	ActionWritable = "writable"
)

// actionsOf lists what can be done to a loop or heartbeat in state: pause while it is active, resume while it is paused or done, and
// stop and a change of its writable folders always.
func actionsOf(state string) []string {
	out := []string{}
	switch state {
	case active:
		out = append(out, ActionPause)
	case paused, done:
		out = append(out, ActionResume)
	}
	return append(out, ActionStop, ActionWritable)
}

// setter names the chat app sender who set a loop or heartbeat as clients show it, or empty when the local user or a client set it.
func setter(by tools.Author) string {
	return cmp.Or(by.Name, by.ID)
}

// every parses a duration string, returning 0 if text is blank.
func every(text string) (time.Duration, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, nil
	}
	length, ok := runner.Interval(text)
	if !ok {
		return 0, refused(fmt.Errorf("%s is not a valid duration. Use a value such as 5m or 1h.", text))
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
	// The loop is written in one step and the answer is built after it, so a request whose client went away writes it whole or not at all.
	scope := cfg.Profile() + "\x00" + request.GetSession()
	return s.setLoops.Once(ctx, scope, request.GetRequestId(), func() (*loopsv1.ChangeResponse, error) {
		said, err := s.loops.SetLoop(ctx, cfg, request.GetSession(), LoopSpec{Interval: interval, Prompt: request.GetPrompt(),
			Times: int(request.GetTimes()), Until: request.GetUntil(), Later: request.GetLater(), Forever: request.GetForever(),
			Writable: request.GetWritable()})
		if err != nil {
			return nil, refused(err)
		}
		return &loopsv1.ChangeResponse{Message: said}, nil
	})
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
		return nil, refused(errors.New("A heartbeat requires an idle interval, such as 10m."))
	}
	scope := cfg.Profile() + "\x00" + request.GetSession()
	return s.setBeats.Once(ctx, scope, request.GetRequestId(), func() (*loopsv1.ChangeResponse, error) {
		msg, err := s.loops.SetHeartbeat(ctx, cfg, request.GetSession(), interval, request.GetPrompt(), request.GetWritable())
		if err != nil {
			return nil, refused(err)
		}
		return &loopsv1.ChangeResponse{Message: msg}, nil
	})
}

// SetWritable replaces the writable folders for a session's loop or heartbeat, returning NotFound if no entry exists.
func (s *service) SetWritable(ctx context.Context, request *loopsv1.SetWritableRequest) (*loopsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	msg, err := s.loops.Writable(ctx, cfg, request.GetSession(), request.GetKind(), request.GetWritable())
	var missing unset
	if errors.As(err, &missing) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, refused(err)
	}
	return &loopsv1.ChangeResponse{Message: msg}, nil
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

// change pauses, resumes, or stops the loop or heartbeat for the requested session.
func (s *service) change(ctx context.Context, request *loopsv1.LoopRequest, verb string) (*loopsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if kind := request.GetKind(); kind != KindLoop && kind != KindHeartbeat {
		return nil, refused(errors.New("Specify either loop or heartbeat."))
	}
	msg, err := s.loops.Control(ctx, cfg, request.GetSession(), request.GetKind(), verb)
	if err != nil {
		return nil, refused(err)
	}
	return &loopsv1.ChangeResponse{Message: msg}, nil
}
