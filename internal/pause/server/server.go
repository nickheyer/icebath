package server

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/server"
	pausev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
)

type service struct {
	config *config.Config
	pause  *pause.Pause

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	paused   server.Receipts[*pausev1.PauseResponse]
	unpaused server.Receipts[*pausev1.UnpauseResponse]
}

// Register mounts the PauseService RPC handler and reports active stops as health remarks.
func Register(host *server.Server, cfg *config.Config, ps *pause.Pause) {
	host.Register(&service{config: cfg, pause: ps})
}

func (s *service) Mount(services *connect.Server) {
	pausev1connect.RegisterPauseServiceHandler(services, s)
}

// Guards keeps lifting the emergency stop to the user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		pausev1connect.PauseServiceUnpauseProcedure: server.CanLower,
	}
}

// Get returns active stops, any stop covering the requested profile, and suspended work categories.
func (s *service) Get(ctx context.Context, request *pausev1.GetRequest) (*pausev1.GetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &pausev1.GetResponse{}
	for _, stop := range s.pause.Stops() {
		response.Stops = append(response.Stops, message(stop))
	}
	if stop, held := s.pause.Paused(cfg.Profile()); held {
		response.Holding = message(stop)
	}
	for _, hold := range s.pause.Holds(cfg) {
		response.Holds = append(response.Holds, &pausev1.Hold{Title: hold.Title, Resume: hold.Resume, Waiting: int32(hold.Waiting)})
	}
	return response, nil
}

// holdsEvery polls waiting work counts while a stop is active, since queue counts can change without stop changes.
const holdsEvery = 5 * time.Second

// Watch streams pause state updates on stop changes and every holdsEvery while paused.
func (s *service) Watch(ctx context.Context, request *pausev1.GetRequest, stream pausev1connect.PauseServiceWatchServerStream) error {
	changed, stop := s.pause.Changes()
	defer stop()
	var last *pausev1.GetResponse
	for {
		response, err := s.Get(ctx, request)
		if err != nil {
			return err
		}
		if !proto.Equal(response, last) {
			if err := stream.Send(response); err != nil {
				return err
			}
			last = response
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if len(response.GetStops()) > 0 {
			timer = time.NewTimer(holdsEvery)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// Pause activates a global or per-profile emergency stop.
func (s *service) Pause(ctx context.Context, request *pausev1.PauseRequest) (*pausev1.PauseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	if request.GetEverything() {
		profile = ""
	}
	return s.paused.Once(ctx, cfg.Profile()+"\x00"+profile, request.GetRequestId(), func() (*pausev1.PauseResponse, error) {
		stop, already, stopped, err := s.pause.Engage(ctx, profile, who(ctx), request.GetReason())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &pausev1.PauseResponse{Stop: message(stop), Already: already,
			Said: pause.Engaged(stop, already && request.GetReason() == "", stopped > 0)}, nil
	})
}

// Unpause lifts the requested stops, or both global and profile stops when no scope is specified.
func (s *service) Unpause(ctx context.Context, request *pausev1.UnpauseRequest) (*pausev1.UnpauseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scopes := []string{"", cfg.Profile()}
	switch {
	case request.GetEverything():
		scopes = []string{""}
	case request.GetOnlyProfile():
		scopes = []string{cfg.Profile()}
	}
	return s.unpaused.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*pausev1.UnpauseResponse, error) {
		lifted, err := s.pause.Lift(ctx, scopes...)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		response := &pausev1.UnpauseResponse{}
		for _, stop := range lifted {
			response.Lifted = append(response.Lifted, message(stop))
		}
		still, held := s.pause.Paused(cfg.Profile())
		response.Said = pause.Lifted(lifted, still, held)
		return response, nil
	})
}

// Remarks reports active stops for server health checks.
func (s *service) Remarks(context.Context) []server.Remark {
	var remarks []server.Remark
	for _, stop := range s.pause.Stops() {
		remarks = append(remarks, server.Remark{Name: "pause", Title: "Emergency stop", Says: stop.Notice()})
	}
	return remarks
}

// who describes the local or remote caller for stop metadata.
func who(ctx context.Context) string {
	if server.Elsewhere(ctx) {
		return "an icebath client on another computer"
	}
	return "you in your icebath client"
}

func message(stop pause.Stop) *pausev1.Stop {
	out := &pausev1.Stop{Profile: stop.Profile, By: stop.By, Reason: stop.Reason, Scope: stop.Scope(), Notice: stop.Notice()}
	if !stop.At.IsZero() {
		out.At = timestamppb.New(stop.At)
	}
	return out
}
