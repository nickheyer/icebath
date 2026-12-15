package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	securityv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config   *config.Config
	security *security.Security
}

func Register(host *server.Server, cfg *config.Config, audit *security.Security) {
	host.Register(&service{config: cfg, security: audit})
}

func (s *service) Mount(services *connect.Server) {
	securityv1connect.RegisterSecurityServiceHandler(services, s)
}

// Guards keeps dismissing and repairing audit findings to the user.
func (s *service) Guards() map[string]string {
	return map[string]string{
		securityv1connect.SecurityServiceRepairProcedure:  server.CanLower,
		securityv1connect.SecurityServiceDismissProcedure: server.CanLower,
	}
}

// Threshold parses fail_on into a Severity, defaulting to Critical when empty.
func Threshold(word string) (security.Severity, error) {
	if word == "" {
		return security.Critical, nil
	}
	severity, ok := security.ParseSeverity(word)
	if !ok || severity == security.Unknown {
		return 0, connect.NewError(connect.CodeInvalidArgument, "fail_on must be critical, high, medium, or low, not "+word+".")
	}
	return severity, nil
}

func (s *service) Audit(ctx context.Context, request *securityv1.AuditRequest) (*securityv1.AuditResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	threshold, err := Threshold(request.GetFailOn())
	if err != nil {
		return nil, err
	}
	report, err := s.security.Audit(ctx, cfg, security.Audit{Skip: request.GetSkip(), Offline: request.GetOffline()})
	if err != nil {
		return nil, err
	}
	return &securityv1.AuditResponse{Report: Report(lang.Of(ctx), report, threshold)}, nil
}

func (s *service) Report(ctx context.Context, request *securityv1.ReportRequest) (*securityv1.ReportResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	threshold, err := Threshold(request.GetFailOn())
	if err != nil {
		return nil, err
	}
	report, ok := s.security.Last(cfg)
	if !ok {
		return &securityv1.ReportResponse{}, nil
	}
	return &securityv1.ReportResponse{Report: Report(lang.Of(ctx), report, threshold)}, nil
}

func (s *service) Repair(ctx context.Context, request *securityv1.RepairRequest) (*securityv1.RepairResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	threshold, err := Threshold(request.GetFailOn())
	if err != nil {
		return nil, err
	}
	repaired, report, err := s.security.Repair(ctx, cfg, request.GetIds())
	if err != nil {
		return nil, err
	}
	response := &securityv1.RepairResponse{Report: Report(lang.Of(ctx), report, threshold)}
	for _, done := range repaired {
		response.Repaired = append(response.Repaired, &securityv1.Repaired{Id: done.ID, Title: done.Title, Said: done.Said, Failure: done.Failure})
	}
	return response, nil
}

func (s *service) Dismiss(ctx context.Context, request *securityv1.DismissRequest) (*securityv1.DismissResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	threshold, err := Threshold(request.GetFailOn())
	if err != nil {
		return nil, err
	}
	report, err := s.security.Dismiss(cfg, request.GetIds(), request.GetRestore())
	if err != nil {
		return nil, err
	}
	return &securityv1.DismissResponse{Report: Report(lang.Of(ctx), report, threshold)}, nil
}

// Report converts a security.Report into a protobuf Report with localized check titles.
func Report(l *lang.Language, report security.Report, threshold security.Severity) *securityv1.Report {
	out := &securityv1.Report{Profile: report.Profile, Failed: report.Failed(threshold)}
	if !report.At.IsZero() {
		out.At = timestamppb.New(report.At)
	}
	for _, found := range report.Findings {
		out.Findings = append(out.Findings, &securityv1.Finding{Id: found.ID, Check: found.Check, Severity: found.Severity.String(),
			Title: found.Title, About: found.About, Fix: found.Fix, Repairs: found.Repairs, Dismissed: found.Dismissed, Global: found.Global,
			CheckTitle: l.Copy("audit:"+found.Check+":title", found.CheckTitle)})
	}
	for _, ran := range report.Checks {
		out.Checks = append(out.Checks, &securityv1.Check{Name: ran.Name, Title: l.Copy("audit:"+ran.Name+":title", ran.Title),
			Looked: ran.Looked, Failure: ran.Failure,
			Skipped: ran.Skipped, Findings: int32(ran.Findings), Global: ran.Global, Online: ran.Online})
	}
	return out
}
