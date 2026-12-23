package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
)

// host defines the gateway operations used by the Connect service.
type host interface {
	Statuses(profile string) []gateway.Status
	Reconnect(profile, platform string) error
	Platform(cfg *config.Config, name string) (gateway.Platform, bool)
	Keep()
	PlacesOf(ctx context.Context, profile string, platform gateway.Platform) []gateway.Place
	Places(ctx context.Context, profile string) []gateway.Place
	ServesSessionsOnly() bool
	// Listen calls fn with the profile whose chat app list moved, until stop is called.
	Listen(fn func(profile string)) (stop func())
}

type service struct {
	config  *config.Config
	gateway host
	verbs   *Verbs
	// Answers of the Handoff requests that carried a request ID, so a request sent again gets the first answer instead of moving the
	// session a second time
	handed server.Receipts[*gatewayv1.HandoffResponse]
	// Answers of the Reconnect and Pause requests that carried a request ID, so a request sent again gets the first answer instead of
	// dropping the connection again or finding it paused or resumed already
	reconnected server.Receipts[*gatewayv1.ReconnectResponse]
	paused      server.Receipts[*gatewayv1.PauseResponse]
}

// Register serves GatewayService and returns the verbs it shares with /chatapps. programs installs the program a chat app needs when
// a person fixes it.
func Register(srv *server.Server, cfg *config.Config, gw *gateway.Gateway, programs *packages.Packages) *Verbs {
	verbs := &Verbs{config: cfg, gateway: gw, programs: programs}
	srv.Register(&service{config: cfg, gateway: gw, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	gatewayv1connect.RegisterGatewayServiceHandler(services, s)
}

// Guards holds turning a chat app on or off, and fixing one, to callers that may lower a protection. Turn writes the chat app's
// enabled setting, which a ConfigService write of the same setting needs that standing for, and a chat app turned on lets remote
// senders reach the agent. Fix writes the setting a remedy names or installs a program.
func (s *service) Guards() map[string]string {
	return map[string]string{
		gatewayv1connect.GatewayServiceTurnProcedure: server.CanLower,
		gatewayv1connect.GatewayServiceFixProcedure:  server.CanLower,
	}
}

func (s *service) List(ctx context.Context, request *gatewayv1.ListRequest) (*gatewayv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Apps(cfg), nil
}

// Watch sends the List answer now, then again whenever it changes: the gateway moved the profile's list, a setting of the profile was
// written, or a failing app passed the reconnect alert time. An answer equal to the last one sent is not sent again.
func (s *service) Watch(ctx context.Context, request *gatewayv1.ListRequest, out gatewayv1connect.GatewayServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	poke := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	defer cfg.Follow(poke)()
	defer s.gateway.Listen(func(profile string) {
		if profile == cfg.Profile() {
			poke()
		}
	})()
	var last *gatewayv1.ListResponse
	for {
		listed := s.verbs.Apps(cfg)
		if last == nil || !proto.Equal(listed, last) {
			if err := out.Send(listed); err != nil {
				return err
			}
			last = listed
		}
		var timer *time.Timer
		var due <-chan time.Time
		if at := s.verbs.due(cfg); !at.IsZero() {
			timer = time.NewTimer(max(time.Until(at), 0))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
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

func (s *service) Reconnect(ctx context.Context, request *gatewayv1.ReconnectRequest) (*gatewayv1.ReconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + strings.TrimSpace(request.GetApp())
	return s.reconnected.Once(ctx, scope, request.GetRequestId(), func() (*gatewayv1.ReconnectResponse, error) {
		if _, err := s.verbs.Reconnect(cfg, request.GetApp()); err != nil {
			return nil, answer(err)
		}
		return &gatewayv1.ReconnectResponse{}, nil
	})
}

func (s *service) Turn(ctx context.Context, request *gatewayv1.TurnRequest) (*gatewayv1.TurnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if _, err := s.verbs.Turn(cfg, request.GetApp(), request.GetOn()); err != nil {
		return nil, answer(err)
	}
	return &gatewayv1.TurnResponse{}, nil
}

// Fix streams the progress lines of the fix of a chat app, then what it did.
func (s *service) Fix(ctx context.Context, request *gatewayv1.FixRequest, out gatewayv1connect.GatewayServiceFixServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var sent error
	progress := func(line string) {
		if sent == nil {
			sent = out.Send(&gatewayv1.FixResponse{Part: &gatewayv1.FixResponse_Progress{Progress: line}})
		}
	}
	said, err := s.verbs.Fix(ctx, cfg, request.GetApp(), request.GetConsented(), progress)
	switch {
	case sent != nil:
		return sent
	case err != nil:
		return answer(err)
	}
	return out.Send(&gatewayv1.FixResponse{Part: &gatewayv1.FixResponse_Said{Said: said}})
}

func (s *service) Chats(ctx context.Context, request *gatewayv1.ChatsRequest) (*gatewayv1.ChatsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	platform, ok := s.gateway.Platform(cfg, request.GetApp())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("Unknown chat app %s.", request.GetApp()))
	}
	// Query chats only for the requested platform.
	response := &gatewayv1.ChatsResponse{}
	for _, place := range s.gateway.PlacesOf(ctx, cfg.Profile(), platform) {
		chat := &gatewayv1.Chat{Address: strings.TrimPrefix(place.Target, platform.Name+":"),
			Title: place.Chat.Title, Kind: place.Chat.Kind, Home: place.Home}
		s.muteOf(cfg.Profile(), platform.Name, chat, place.Chat)
		response.Chats = append(response.Chats, chat)
	}
	return response, nil
}
