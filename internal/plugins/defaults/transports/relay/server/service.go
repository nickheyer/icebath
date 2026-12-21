package server

import (
	"context"
	"slices"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	relayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/relay/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/relay/v1/relayv1connect"
)

type service struct {
	config *config.Config
	relay  *Relay
}

// Serve registers the relay Connect RPC service.
func Serve(registry *server.Registry, cfg *config.Config, relay *Relay) {
	registry.Register(&service{config: cfg, relay: relay})
}

func (s *service) Mount(services *connect.Server) {
	relayv1connect.RegisterRelayServiceHandler(services, s)
}

// Guards keeps to the user issuing a relay client key and issuing it again, which let another program use the profile's model accounts
// through this server, as a ConfigService write of the relay settings and ProviderService.KeepKey are kept. Removing a client only takes
// its key away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		relayv1connect.RelayServiceAddClientProcedure:   server.CanLower,
		relayv1connect.RelayServiceRenewClientProcedure: server.CanLower,
	}
}

func refuse(err error) error {
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *relayv1.StatusRequest) (*relayv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing := s.relay.Standing(cfg)
	address, _ := addresses(cfg)
	response := &relayv1.StatusResponse{Enabled: standing.On, Address: standing.Address, Loopback: Loopback(address), Listening: standing.Listening,
		Here: standing.Here, Problem: standing.Problem, Notice: relayconfig.Notice, Log: LogPath(cfg)}
	clients, err := s.relay.Clients(cfg)
	if err != nil {
		return nil, refuse(err)
	}
	for _, client := range clients {
		out := &relayv1.Client{Name: client.Name, Made: timestamppb.New(client.Made), Providers: client.Providers, Limit: int32(client.Limit),
			Requests: client.Used.Requests, Refused: client.Used.Refused, Input: client.Used.Input, Output: client.Used.Output,
			CacheRead: client.Used.CacheRead, Reasoning: client.Used.Reasoning, Cost: client.Used.Cost}
		if !client.Used.Last.IsZero() {
			out.Last = timestamppb.New(client.Used.Last)
		}
		response.Clients = append(response.Clients, out)
	}
	allowed := cfg.GetStringSlice(relayconfig.Providers)
	for _, instance := range s.relay.providers.Instances(cfg) {
		response.Providers = append(response.Providers, &relayv1.Provider{Name: instance.ID, Title: instance.Label(),
			Offered: len(allowed) == 0 || slices.Contains(allowed, instance.ID)})
	}
	return response, nil
}

func (s *service) AddClient(ctx context.Context, request *relayv1.AddClientRequest) (*relayv1.KeyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key, err := s.relay.AddClient(cfg, request.GetName(), request.GetProviders(), int(request.GetLimit()))
	if err != nil {
		return nil, refuse(err)
	}
	return &relayv1.KeyResponse{Key: key}, nil
}

func (s *service) RenewClient(ctx context.Context, request *relayv1.ClientRequest) (*relayv1.KeyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key, err := s.relay.RenewClient(cfg, request.GetName())
	if err != nil {
		return nil, refuse(err)
	}
	return &relayv1.KeyResponse{Key: key}, nil
}

func (s *service) RemoveClient(ctx context.Context, request *relayv1.ClientRequest) (*relayv1.RemoveClientResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.relay.RemoveClient(cfg, request.GetName()); err != nil {
		return nil, refuse(err)
	}
	return &relayv1.RemoveClientResponse{}, nil
}

func (s *service) Models(ctx context.Context, request *relayv1.ModelsRequest) (*relayv1.ModelsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &relayv1.ModelsResponse{}
	for _, model := range s.relay.Models(ctx, cfg, Client{}) {
		response.Models = append(response.Models, model.ID)
	}
	return response, nil
}
