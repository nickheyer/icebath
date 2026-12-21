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

// host defines the gateway operations used by the Connect service.
type host interface {
	Statuses(profile string) []gateway.Status
	Reconnect(profile, platform string) error
	Platform(cfg *config.Config, name string) (gateway.Platform, bool)
	Keep()
	PlacesOf(ctx context.Context, profile string, platform gateway.Platform) []gateway.Place
	Places(ctx context.Context, profile string) []gateway.Place
	ServesSessionsOnly() bool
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

// Guards holds turning a chat app on or off to callers that may lower a protection: Turn writes the chat app's enabled setting, which
// a ConfigService write of the same setting needs that standing for, and a chat app turned on lets remote senders reach the agent.
func (s *service) Guards() map[string]string {
	return map[string]string{
		gatewayv1connect.GatewayServiceTurnProcedure: server.CanLower,
	}
}

// state maps a gateway status to its protobuf State.
// Default-enabled apps without credentials appear as OFF; user-enabled apps missing settings appear as INCOMPLETE.
func state(cfg *config.Config, status gateway.Status) gatewayv1.State {
	switch {
	case !status.Wanted && !gateway.Chosen(cfg, status.Platform):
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
	// Apps without a local connection are either starting locally or connected in another process.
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
		// Ignore stale connection diagnostics for disabled or unconfigured apps.
		if status.Wanted {
			app.Problem, app.Note, app.Needs = status.Problem, status.Note, status.Needs
			if remedy := status.Remedy; remedy != nil {
				app.Remedy = &gatewayv1.Remedy{Key: remedy.Key, State: remedy.State, Ask: remedy.Ask}
			}
			app.Account, app.Webhook = strs.Filled(status.Identity.Name, status.Identity.ID), status.Webhook
			if !status.Since.IsZero() {
				app.Since = timestamppb.New(status.Since)
			}
			if !status.Next.IsZero() {
				app.Next = timestamppb.New(status.Next)
			}
		}
		s.pauseOf(cfg.Profile(), status, app)
		response.Apps = append(response.Apps, app)
	}
	return response, nil
}

func (s *service) Reconnect(ctx context.Context, request *gatewayv1.ReconnectRequest) (*gatewayv1.ReconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Preserve host error text so the user sees why the reconnect was refused.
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
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("Unknown chat app %s.", request.GetApp()))
	}
	if request.GetOn() && platform.Ready != nil && !platform.Ready(cfg) {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Sprintf("%s is missing required settings. Fill them in under /settings %s, then turn it on.",
				platform.Title, gatewayconfig.Platform(platform.Name)))
	}
	if err := cfg.Set(gatewayconfig.Enabled(platform.Name), request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// Apply the connection state change immediately instead of waiting for the next poll.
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
