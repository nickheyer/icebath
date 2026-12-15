package server

import (
	"context"
	"slices"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	securityguidancev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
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

func (s *service) Status(ctx context.Context, request *securityguidancev1.StatusRequest) (*securityguidancev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	counts := map[[2]string]int{}
	for _, t := range s.guidance.Tallies() {
		counts[[2]string{t.Rule, t.Outcome}] += t.Count
	}
	response := &securityguidancev1.StatusResponse{Enabled: guidance.On(cfg), Mode: guidance.Mode(cfg),
		Repeat: cfg.GetBool(securityguidanceconfig.Repeat), Overrides: guidance.Overrides(cfg)}
	for _, rule := range guidance.Rules {
		response.Rules = append(response.Rules, &securityguidancev1.Rule{Name: rule.Name, Title: rule.Title, About: rule.About,
			On: !slices.Contains(off, rule.Name), Warned: int32(counts[[2]string{rule.Name, guidance.Warned}]),
			Refused: int32(counts[[2]string{rule.Name, guidance.Refused}]), Broken: s.guidance.Broken()[rule.Name]})
	}
	return response, nil
}

func (s *service) Rule(ctx context.Context, request *securityguidancev1.RuleRequest) (*securityguidancev1.RuleResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.verbs.Rule(cfg, request.GetName(), request.GetOn()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return &securityguidancev1.RuleResponse{}, nil
}

func (s *service) Scan(ctx context.Context, request *securityguidancev1.ScanRequest) (*securityguidancev1.ScanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	findings, err := s.verbs.Scan(cfg, request.GetPath(), request.GetText())
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	response := &securityguidancev1.ScanResponse{}
	for _, f := range findings {
		response.Findings = append(response.Findings, &securityguidancev1.Finding{Name: f.Name, Reminder: f.Reminder})
	}
	if len(findings) > 0 {
		response.Guidance = guidance.Text(findings)
	}
	return response, nil
}

// Command executes a /security-guidance command string for the requested profile.
func (s *service) Command(ctx context.Context, request *securityguidancev1.CommandRequest) (*securityguidancev1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := slash.Answered(s.verbs.Run(ctx, From{Profile: cfg.Profile()}, request.GetLine()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &securityguidancev1.CommandResponse{Said: said}, nil
}
