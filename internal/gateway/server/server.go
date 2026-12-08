package server

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The host of the chat apps as the service asks it
type host interface {
	Statuses(profile string) []gateway.Status
	Reconnect(profile, platform string) error
	Platform(cfg *config.Config, name string) (gateway.Platform, bool)
	Keep()
	PlacesOf(ctx context.Context, profile string, platform gateway.Platform) []gateway.Place
}

type service struct {
	config  *config.Config
	gateway host
}

func Register(host *server.Server, cfg *config.Config, gw *gateway.Gateway) {
	host.Register(&service{config: cfg, gateway: gw})
}

func (s *service) Mount(services *connect.Server) {
	gatewayv1connect.RegisterGatewayServiceHandler(services, s)
}

// How a connection stands as the screens name it
func state(cfg *config.Config, status gateway.Status) gatewayv1.State {
	switch {
	case !status.Wanted && !cfg.GetBool(gatewayconfig.Enabled(status.Platform.Name)):
		return gatewayv1.State_STATE_OFF
	case !status.Wanted:
		return gatewayv1.State_STATE_INCOMPLETE
	}
	switch status.State {
	case gateway.Connecting:
		return gatewayv1.State_STATE_CONNECTING
	case gateway.Connected:
		return gatewayv1.State_STATE_CONNECTED
	case gateway.Failed:
		return gatewayv1.State_STATE_FAILED
	}
	// An app this icebath is about to connect has no connection yet, as one another icebath connects has none here
	if status.Here {
		return gatewayv1.State_STATE_CONNECTING
	}
	return gatewayv1.State_STATE_ELSEWHERE
}

func (s *service) List(ctx context.Context, request *gatewayv1.ListRequest) (*gatewayv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &gatewayv1.ListResponse{}
	for _, status := range s.gateway.Statuses(cfg.Profile()) {
		app := &gatewayv1.App{Name: status.Platform.Name, Title: status.Platform.Title, About: status.Platform.About, State: state(cfg, status),
			Section: gatewayconfig.Platform(status.Platform.Name)}
		// What a connection that is gone last said of itself says nothing of an app that is turned off or lacks something
		if status.Wanted {
			app.Problem, app.Note, app.Needs = status.Problem, status.Note, status.Needs
			if remedy := status.Remedy; remedy != nil {
				app.Remedy = &gatewayv1.Remedy{Key: remedy.Key, State: remedy.State, Ask: remedy.Ask}
			}
			app.Account = strs.Filled(status.Identity.Name, status.Identity.ID)
			if !status.Since.IsZero() {
				app.Since = timestamppb.New(status.Since)
			}
			if !status.Next.IsZero() {
				app.Next = timestamppb.New(status.Next)
			}
		}
		response.Apps = append(response.Apps, app)
	}
	return response, nil
}

func (s *service) Reconnect(ctx context.Context, request *gatewayv1.ReconnectRequest) (*gatewayv1.ReconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// What the host refuses is the user's to put right, said as the host words it
	if err := s.gateway.Reconnect(cfg.Profile(), request.GetApp()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &gatewayv1.ReconnectResponse{}, nil
}

func (s *service) Turn(ctx context.Context, request *gatewayv1.TurnRequest) (*gatewayv1.TurnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	platform, ok := s.gateway.Platform(cfg, request.GetApp())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no chat app named %s.", request.GetApp()))
	}
	if err := cfg.Set(gatewayconfig.Enabled(platform.Name), request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// The connection is made or closed now rather than at the host's next look
	s.gateway.Keep()
	return &gatewayv1.TurnResponse{}, nil
}

func (s *service) Chats(ctx context.Context, request *gatewayv1.ChatsRequest) (*gatewayv1.ChatsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	platform, ok := s.gateway.Platform(cfg, request.GetApp())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no chat app named %s.", request.GetApp()))
	}
	// The app named is the only one asked for its chats
	response := &gatewayv1.ChatsResponse{}
	for _, place := range s.gateway.PlacesOf(ctx, cfg.Profile(), platform) {
		response.Chats = append(response.Chats, &gatewayv1.Chat{Address: strings.TrimPrefix(place.Target, platform.Name+":"),
			Title: place.Chat.Title, Kind: place.Chat.Kind, Home: place.Home})
	}
	return response, nil
}
