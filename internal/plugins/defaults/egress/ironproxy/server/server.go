package server

import (
	"context"
	"errors"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	ironterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/server"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config  *config.Config
	egress  *ironterminal.Egress
	secrets *secrets.Registry
	// One lock for each profile, a channel with room for one, that starting, stopping and restarting its proxy take, so a request sent
	// again while the first still runs waits for it and finds the proxy as the first left it
	proxies sync.Map
	// Answers of the Stop and Restart requests that carried a request ID
	stopped   server.Receipts[*egressv1.StopResponse]
	restarted server.Receipts[*egressv1.RestartResponse]
}

// Register mounts EgressService, guards every write to the key proxy switch, and returns the verbs /egress runs.
func Register(registry *server.Registry, cfg *config.Config, egress *ironterminal.Egress, sources *secrets.Registry) *Verbs {
	s := &service{config: cfg, egress: egress, secrets: sources}
	registry.Register(s)
	cfg.Guard(ironconfig.Enabled, config.Guard{Write: s.guard})
	return &Verbs{service: s}
}

func (s *service) Mount(services *connect.Server) {
	egressv1connect.RegisterEgressServiceHandler(services, s)
}

// Guards keeps turning the key proxy on and off, stopping it and restarting it to the user, as writing its switch through
// ConfigService.Set is: with the proxy off, or stopped while it is not required, a sandbox starts without it and its traffic no longer
// passes the proxy's rules. An agent process never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		egressv1connect.EgressServiceTurnProcedure:    server.CanLower,
		egressv1connect.EgressServiceStopProcedure:    server.CanLower,
		egressv1connect.EgressServiceRestartProcedure: server.CanLower,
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

// RotateWarning is what replacing the stand-in tokens does to running Docker sandboxes.
const RotateWarning = "New stand-in tokens replace the old ones, so running Docker sandboxes are refused by providers until they restart."

// UncoveredNote says why the named provider variables keep their real keys inside sandboxes, or "" when there are none.
func UncoveredNote(uncovered []string) string {
	if len(uncovered) == 0 {
		return ""
	}
	return "These providers sign requests or make short-lived tokens, so their real keys stay inside the sandbox: " + strs.And(uncovered) + "."
}

func (s *service) Status(ctx context.Context, request *egressv1.StatusRequest) (*egressv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.status(ctx, cfg), nil
}

// status reports the key proxy of cfg.
func (s *service) status(ctx context.Context, cfg *config.Config) *egressv1.StatusResponse {
	status := s.egress.Status(ctx, cfg)
	uncovered := ironterminal.Uncovered(cfg, nil)
	response := &egressv1.StatusResponse{Enabled: cfg.GetBool(ironconfig.Enabled), Binary: status.Binary, Version: status.Version, Config: status.Config,
		Authority: status.Authority, Port: int32(status.Port), Pid: int32(status.PID), Listening: status.Listening,
		CredentialSource: credentialSource(cfg), Enforce: cfg.GetBool(ironconfig.Enforce), Uncovered: uncovered,
		UncoveredNote: UncoveredNote(uncovered)}
	for _, m := range s.egress.Mappings(cfg) {
		response.Mappings = append(response.Mappings, mapping(m))
	}
	if len(response.Mappings) > 0 {
		response.RotateWarning = RotateWarning
	}
	return response
}

func (s *service) Start(ctx context.Context, request *egressv1.StartRequest) (*egressv1.StartResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.start(ctx, cfg)
}

// hold waits until no other start, stop or restart of the proxy of cfg's profile runs, takes the proxy for the caller and returns its
// release. It fails when ctx ends first.
func (s *service) hold(ctx context.Context, cfg *config.Config) (func(), error) {
	held, _ := s.proxies.LoadOrStore(cfg.Profile(), make(chan struct{}, 1))
	lock := held.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled,
			"The request was cancelled while the key proxy was still starting or stopping for another one.")
	}
}

// start starts the profile's proxy once the start checks pass (Hide is on and the Bitwarden settings are complete), and answers their
// refusal otherwise.
func (s *service) start(ctx context.Context, cfg *config.Config) (*egressv1.StartResponse, error) {
	release, err := s.hold(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.launch(ctx, cfg)
}

// launch is start for a caller that holds the proxy of cfg's profile.
func (s *service) launch(ctx context.Context, cfg *config.Config) (*egressv1.StartResponse, error) {
	response := &egressv1.StartResponse{}
	start, refusal, hint, notes := ironterminal.PlanStart(cfg, s.secrets)
	if refusal != "" {
		response.Refusal, response.Hint = refusal, hint
		return response, nil
	}
	response.Notes = append(response.Notes, notes...)
	status, err := s.egress.Start(ctx, cfg, start)
	if err != nil {
		return nil, refuse(err)
	}
	if status.PID == 0 {
		return nil, refuse(errors.New("iron-proxy failed to start. Check iron-proxy.log in the key proxy folder."))
	}
	response.Pid, response.Port, response.Listening = int32(status.PID), int32(status.Port), status.Listening
	return response, nil
}

func (s *service) Stop(ctx context.Context, request *egressv1.StopRequest) (*egressv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.stopped.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*egressv1.StopResponse, error) {
		stopped, err := s.stop(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return &egressv1.StopResponse{Stopped: stopped}, nil
	})
}

// stop stops the proxy of cfg's profile once no other start, stop or restart of it runs, and reports whether one was running.
func (s *service) stop(ctx context.Context, cfg *config.Config) (bool, error) {
	release, err := s.hold(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer release()
	return s.egress.Stop(cfg)
}

func (s *service) Restart(ctx context.Context, request *egressv1.RestartRequest) (*egressv1.RestartResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.restarted.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*egressv1.RestartResponse, error) {
		// A restart once begun runs to its end, so a request sent again after a lost connection reads its answer.
		return s.restart(context.WithoutCancel(ctx), cfg)
	})
}

// restart stops the profile's proxy and starts it again, so it reads the real keys again: it reads them only when it starts.
func (s *service) restart(ctx context.Context, cfg *config.Config) (*egressv1.RestartResponse, error) {
	release, err := s.hold(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	stopped, err := s.egress.Stop(cfg)
	if err != nil {
		return nil, refuse(errors.New("Failed to stop the key proxy. " + strs.Full(err.Error())))
	}
	started, err := s.launch(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &egressv1.RestartResponse{Stopped: stopped, Started: started}, nil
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
