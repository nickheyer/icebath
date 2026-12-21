package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/server"
	egressv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
)

type service struct {
	config  *config.Config
	egress  *ironterminal.Egress
	secrets *secrets.Registry
}

func Register(registry *server.Registry, cfg *config.Config, egress *ironterminal.Egress, sources *secrets.Registry) {
	s := &service{config: cfg, egress: egress, secrets: sources}
	registry.Register(s)
	cfg.Guard(ironconfig.Enabled, config.Guard{Write: s.guard})
}

func (s *service) Mount(services *connect.Server) {
	egressv1connect.RegisterEgressServiceHandler(services, s)
}

// Guards keeps turning the key proxy on and off, and stopping it, to the user, as writing its switch through ConfigService.Set is: with
// the proxy off, or stopped while it is not required, a sandbox starts without it and its traffic no longer passes the proxy's rules.
// An agent process never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		egressv1connect.EgressServiceTurnProcedure: server.CanLower,
		egressv1connect.EgressServiceStopProcedure: server.CanLower,
	}
}

func refuse(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func mapping(m ironterminal.Mapping) *egressv1.Mapping {
	return &egressv1.Mapping{Token: m.Token, Env: m.Env, Hosts: m.Hosts, Headers: m.Headers, Aliases: m.Aliases}
}

// credentialSource returns the configured credential source without expanding variable references.
func credentialSource(cfg *config.Config) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(ironconfig.Source)))
}

func (s *service) Status(ctx context.Context, request *egressv1.StatusRequest) (*egressv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	status := s.egress.Status(ctx, cfg)
	response := &egressv1.StatusResponse{Enabled: cfg.GetBool(ironconfig.Enabled), Binary: status.Binary, Version: status.Version, Config: status.Config,
		Authority: status.Authority, Port: int32(status.Port), Pid: int32(status.PID), Listening: status.Listening,
		CredentialSource: credentialSource(cfg), Enforce: cfg.GetBool(ironconfig.Enforce),
		Uncovered: ironterminal.Uncovered(cfg, nil)}
	for _, m := range s.egress.Mappings(cfg) {
		response.Mappings = append(response.Mappings, mapping(m))
	}
	return response, nil
}

func (s *service) Start(ctx context.Context, request *egressv1.StartRequest) (*egressv1.StartResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.start(ctx, cfg, request.GetSetup())
}

// start starts the profile's proxy after validating Hide and Bitwarden settings, unless setup just wrote the config.
func (s *service) start(ctx context.Context, cfg *config.Config, setup bool) (*egressv1.StartResponse, error) {
	start := ironterminal.Start{Install: cfg.GetBool(ironconfig.AutoInstall)}
	response := &egressv1.StartResponse{}
	if !setup {
		planned, refusal, hint, notes := ironterminal.PlanStart(cfg, s.secrets)
		if refusal != "" {
			response.Refusal, response.Hint = refusal, hint
			return response, nil
		}
		response.Notes = append(response.Notes, notes...)
		start = planned
	}
	status, err := s.egress.Start(ctx, cfg, start)
	if err != nil {
		return nil, refuse(err)
	}
	if status.PID == 0 {
		return nil, refuse(errors.New("iron-proxy failed to start. Check iron-proxy.log in the key proxy directory."))
	}
	response.Pid, response.Port, response.Listening = int32(status.PID), int32(status.Port), status.Listening
	return response, nil
}

func (s *service) Stop(ctx context.Context, request *egressv1.StopRequest) (*egressv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	stopped, err := s.egress.Stop(cfg)
	if err != nil {
		return nil, err
	}
	return &egressv1.StopResponse{Stopped: stopped}, nil
}

func (s *service) Reload(ctx context.Context, request *egressv1.ReloadRequest) (*egressv1.ReloadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.egress.Reload(ctx, cfg); err != nil {
		return nil, refuse(err)
	}
	return &egressv1.ReloadResponse{}, nil
}

func (s *service) Text(ctx context.Context, request *egressv1.TextRequest) (*egressv1.TextResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &egressv1.TextResponse{Text: s.egress.Text(ctx, cfg, request.GetShowTokens())}, nil
}
