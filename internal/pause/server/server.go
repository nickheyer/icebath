package server

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/server"
	pausev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
)

type service struct {
	config *config.Config
	pause  *pause.Pause
}

// The emergency stop as a service the windows ask, and as what the health of icebath tells beside whether it is well: a paused icebath is
// well, as a person paused it on purpose and an orchestrator must not start it again for that
func Register(host *server.Server, cfg *config.Config, ps *pause.Pause) {
	host.Register(&service{config: cfg, pause: ps})
}

func (s *service) Mount(services *connect.Server) {
	pausev1connect.RegisterPauseServiceHandler(services, s)
}

// The stops in force, the one that holds the profile and what each feature holds of it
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

// holdsEvery is how often a watch rereads the features' waiting work while a stop is in force. Work can come to wait without any stop
// changing.
const holdsEvery = 5 * time.Second

// Watch sends the stops now, and again each time a stop comes into force or is lifted, until the caller leaves.
// While a stop is in force it rereads every holdsEvery, and sends only changes.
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

// Puts a stop in force over everything or over the profile, by the window that asked
func (s *service) Pause(ctx context.Context, request *pausev1.PauseRequest) (*pausev1.PauseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	if request.GetEverything() {
		profile = ""
	}
	stop, already, stopped, err := s.pause.Engage(ctx, profile, who(ctx), request.GetReason())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &pausev1.PauseResponse{Stop: message(stop), Already: already,
		Said: pause.Engaged(stop, already && request.GetReason() == "", stopped > 0)}, nil
}

// Lifts the stops of the scopes asked for, every stop that holds the profile when none is named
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
}

// What the health of icebath tells of each stop in force
func (s *service) Remarks(context.Context) []server.Remark {
	var remarks []server.Remark
	for _, stop := range s.pause.Stops() {
		remarks = append(remarks, server.Remark{Name: "pause", Title: "Emergency stop", Says: stop.Notice()})
	}
	return remarks
}

// Who a window that asked is, as a stop says it
func who(ctx context.Context) string {
	if server.Remote(ctx) {
		return "a window of the app on another computer"
	}
	return "you in the app"
}

func message(stop pause.Stop) *pausev1.Stop {
	out := &pausev1.Stop{Profile: stop.Profile, By: stop.By, Reason: stop.Reason, Scope: stop.Scope(), Notice: stop.Notice()}
	if !stop.At.IsZero() {
		out.At = timestamppb.New(stop.At)
	}
	return out
}
