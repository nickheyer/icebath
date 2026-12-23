package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	securityguidancev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
)

type service struct {
	config   *config.Config
	guidance *guidance.Guidance
	verbs    *Verbs
}

// Register mounts the SecurityGuidance RPC service and returns the shared command verb handler.
func Register(registry *server.Registry, cfg *config.Config, g *guidance.Guidance) *Verbs {
	verbs := &Verbs{config: cfg, guidance: g}
	registry.Register(&service{config: cfg, guidance: g, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	securityguidancev1connect.RegisterSecurityGuidanceServiceHandler(services, s)
}

// Guards keeps turning the guidance or one of its rules down to the user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		securityguidancev1connect.SecurityGuidanceServiceRuleProcedure:    server.CanLower,
		securityguidancev1connect.SecurityGuidanceServiceCommandProcedure: server.CanLower,
	}
}

// code returns the Connect code an RPC answers with for an error from Verbs.
func code(err error) connect.Code {
	if _, ok := errors.AsType[invalid](err); ok {
		return connect.CodeInvalidArgument
	}
	return connect.CodeFailedPrecondition
}

func (s *service) Status(ctx context.Context, request *securityguidancev1.StatusRequest) (*securityguidancev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.status(cfg), nil
}

// status builds the status of cfg's profile.
func (s *service) status(cfg *config.Config) *securityguidancev1.StatusResponse {
	standings := s.guidance.Standings(cfg)
	active, _ := guidance.Counted(standings)
	mode := guidance.Mode(cfg)
	response := &securityguidancev1.StatusResponse{Enabled: guidance.On(cfg), Mode: mode, Repeat: cfg.GetBool(securityguidanceconfig.Repeat),
		Overrides: guidance.Overrides(cfg), Said: s.verbs.said(cfg, standings), Active: int32(active), Response: modes()[mode]}
	for _, standing := range standings {
		response.Rules = append(response.Rules, rule(standing))
	}
	return response
}

// rule converts what a pattern does in a profile into its protobuf representation.
func rule(standing guidance.Standing) *securityguidancev1.Rule {
	return &securityguidancev1.Rule{Name: standing.Name, Title: standing.Title, About: standing.About, On: standing.On,
		Warned: int32(standing.Warned), Refused: int32(standing.Refused), Broken: standing.Broken, Active: standing.Active,
		State: standing.State(), Tally: standing.Tally()}
}

// Watch sends the status of the profile at once and again whenever it differs: one of the profile's settings or environment overrides
// changed, or a pattern matched a write, until the client closes the stream.
func (s *service) Watch(ctx context.Context, request *securityguidancev1.StatusRequest,
	out securityguidancev1connect.SecurityGuidanceServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	name := cfg.Profile()
	changes := make(chan struct{}, 1)
	tell := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	mine := func(profile string) {
		if profile == "" || profile == name {
			tell()
		}
	}
	defer s.guidance.Listen(mine)()
	defer cfg.Fresh(mine)()
	defer cfg.Follow(tell)()
	var last *securityguidancev1.StatusResponse
	for {
		if status := s.status(cfg); !proto.Equal(status, last) {
			if err := out.Send(status); err != nil {
				return err
			}
			last = status
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		}
	}
}

func (s *service) Rule(ctx context.Context, request *securityguidancev1.RuleRequest) (*securityguidancev1.RuleResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing, said, err := s.verbs.Rule(cfg, request.GetName(), request.GetOn())
	if err != nil {
		return nil, server.Refuse(code(err), err)
	}
	return &securityguidancev1.RuleResponse{Rule: rule(standing), Said: said}, nil
}

func (s *service) Scan(ctx context.Context, request *securityguidancev1.ScanRequest) (*securityguidancev1.ScanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scanned, err := s.verbs.Scan(cfg, request.GetPath(), request.GetText(), request.GetCwd())
	if err != nil {
		return nil, server.Refuse(code(err), err)
	}
	response := &securityguidancev1.ScanResponse{Said: scanned.Said, Path: scanned.Path}
	for _, f := range scanned.Findings {
		finding := &securityguidancev1.Finding{Name: f.Name, Reminder: f.Reminder}
		if found, ok := guidance.Find(f.Name); ok {
			finding.Title, finding.About = found.Title, found.About
		}
		response.Findings = append(response.Findings, finding)
	}
	if len(scanned.Findings) > 0 {
		response.Guidance = guidance.Text(scanned.Findings)
	}
	return response, nil
}

// Command executes a /security-guidance command string for the requested profile.
func (s *service) Command(ctx context.Context, request *securityguidancev1.CommandRequest) (*securityguidancev1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := slash.Answered(s.verbs.Run(ctx, From{Profile: cfg.Profile(), Cwd: request.GetCwd()}, request.GetLine()))
	if err != nil {
		return nil, server.Refuse(code(err), err)
	}
	return &securityguidancev1.CommandResponse{Said: said}, nil
}
