package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	codexappserverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	codex     *codexapptransport.Codex
	providers *provider.Registry
}

func Register(registry *server.Registry, cfg *config.Config, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(&service{config: cfg, codex: codex, providers: providers})
}

func (s *service) Mount(services *connect.Server) {
	codexappserverv1connect.RegisterCodexAppServiceHandler(services, s)
}

func refuse(err error) error {
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *codexappserverv1.StatusRequest) (*codexappserverv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing := s.codex.Standing(ctx, cfg, request.GetLook())
	response := &codexappserverv1.StatusResponse{Program: standing.Program, Version: standing.Version, Problem: standing.Problem,
		Managed: standing.Managed, Folder: standing.Folder, SignIn: standing.SignIn, Least: appserver.Least.String()}
	for _, instance := range s.providers.Instances(cfg) {
		response.Providers = append(response.Providers, &codexappserverv1.Provider{Name: instance.ID, Title: instance.Label(),
			On: instance.Spec.Mode == provider.ModeCodexAppServer})
	}
	for _, live := range standing.Live {
		out := &codexappserverv1.Live{Session: live.Session, Thread: live.Thread, Model: live.Model, Pid: int32(live.PID), Working: live.Working,
			Compactions: int32(live.Compactions), Tokens: live.Tokens, Window: live.Window}
		if !live.Served.IsZero() {
			out.Served = timestamppb.New(live.Served)
		}
		response.Live = append(response.Live, out)
	}
	return response, nil
}

func (s *service) Use(ctx context.Context, request *codexappserverv1.UseRequest) (*codexappserverv1.UseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := Use(ctx, s.codex, s.providers, cfg, request.GetProvider(), request.GetSession(), request.GetOn())
	if err != nil {
		return nil, refuse(err)
	}
	return &codexappserverv1.UseResponse{Note: note}, nil
}

// Has a provider of the profile run on the Codex app, or on its own request format again, for the profile or a session alone: refused for
// a provider whose kind Codex can't reach, and while Codex can't run. What the change means in a sentence
func Use(ctx context.Context, codex *codexapptransport.Codex, providers *provider.Registry, cfg *config.Config, name, session string, on bool) (
	string, error) {
	instance, ok := providers.Instance(cfg, name)
	if !ok {
		return "", fmt.Errorf("The profile has no provider named %s. Its providers are in /providers.", name)
	}
	title := instance.Label()
	where := "in every session of the profile"
	if session != "" {
		where = "in this session"
	}
	if !on {
		if err := codex.Use(ctx, cfg, instance.ID, session, false); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s runs on icebath's own agent %s from the next message.", title, where), nil
	}
	kind := provider.ModeForURL(instance.Spec.BaseURL)
	if spec, known := providers.Spec(instance.Spec.Name); known && kind == "" {
		kind = spec.Mode
	}
	if format, refused := codexapptransport.Unreachable(kind); refused && cfg.GetString(codexappconfig.SignIn) != codexappconfig.ByCodex {
		return "", fmt.Errorf("Codex reaches models over the OpenAI responses API alone, and %s takes %s, so the Codex app can't run it with "+
			"the provider's account. Set Sign-in in /codexapp to Codex's own to have Codex reach OpenAI itself.", title, format)
	}
	if standing := codex.Standing(ctx, cfg, true); standing.Problem != "" {
		return "", errors.New(strs.Full(standing.Problem))
	}
	if err := codex.Use(ctx, cfg, instance.ID, session, true); err != nil {
		return "", err
	}
	note := fmt.Sprintf("%s runs on the Codex app %s from the next message: Codex does the work, and icebath's tools are offered beside its "+
		"own as Tools offered in /codexapp says.", title, where)
	if kind == provider.ModeChatCompletions {
		note += " Codex reaches it over the OpenAI responses API, which " + title + " must serve at its address."
	}
	return note, nil
}

func (s *service) Install(ctx context.Context, request *codexappserverv1.InstallRequest) (*codexappserverv1.InstallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	program, err := s.codex.Install(ctx, cfg)
	if err != nil {
		return nil, refuse(err)
	}
	standing := s.codex.Standing(ctx, cfg, true)
	return &codexappserverv1.InstallResponse{Program: program, Version: standing.Version}, nil
}

func (s *service) Account(ctx context.Context, request *codexappserverv1.AccountRequest) (*codexappserverv1.AccountResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	account, err := s.codex.Account(ctx, cfg)
	if err != nil {
		return nil, refuse(err)
	}
	response := &codexappserverv1.AccountResponse{Signed: account.Signed, Kind: account.Kind, Email: account.Email, Plan: account.Plan}
	if limits := account.Limits; limits != nil {
		for _, window := range []*appserver.RateLimitWindow{limits.Primary, limits.Secondary} {
			if window == nil {
				continue
			}
			limit := &codexappserverv1.Limit{Used: int32(window.UsedPercent)}
			if window.Minutes != nil {
				limit.Minutes = *window.Minutes
			}
			if window.ResetsAt != nil {
				limit.Resets = timestamppb.New(time.Unix(*window.ResetsAt, 0))
			}
			response.Limits = append(response.Limits, limit)
		}
	}
	return response, nil
}

func (s *service) SignIn(ctx context.Context, request *codexappserverv1.SignInRequest) (*codexappserverv1.SignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	signing, err := s.codex.SignIn(ctx, cfg, request.GetDevice())
	if err != nil {
		return nil, refuse(err)
	}
	return &codexappserverv1.SignInResponse{Url: signing.URL, Code: signing.Code}, nil
}

func (s *service) SignOut(ctx context.Context, request *codexappserverv1.SignOutRequest) (*codexappserverv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.codex.SignOut(ctx, cfg); err != nil {
		return nil, refuse(err)
	}
	return &codexappserverv1.SignOutResponse{}, nil
}

func (s *service) Extras(ctx context.Context, request *codexappserverv1.ExtrasRequest) (*codexappserverv1.ExtrasResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	extras, err := s.codex.Extras(ctx, cfg)
	response := &codexappserverv1.ExtrasResponse{}
	if err != nil {
		response.Problem = strs.Full(err.Error())
	}
	for _, plugin := range extras.Plugins {
		response.Plugins = append(response.Plugins, &codexappserverv1.Plugin{Name: plugin.Name, Marketplace: plugin.Marketplace, Enabled: plugin.Enabled})
	}
	for _, server := range extras.Servers {
		response.Servers = append(response.Servers, &codexappserverv1.Server{Name: server.Name, Tools: int32(server.Tools), Auth: server.Auth,
			State: server.State, Failure: server.Failure})
	}
	return response, nil
}
