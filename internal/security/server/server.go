package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	securityv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// service is SecurityService over the audits of every profile the server hosts.
type service struct {
	config   *config.Config
	security *security.Security
	// Answers of the Repair requests that carried a request ID
	repaired server.Receipts[*securityv1.RepairResponse]
}

// Register adds SecurityService to host.
func Register(host *server.Server, cfg *config.Config, audit *security.Security) {
	host.Register(&service{config: cfg, security: audit})
}

// Mount serves SecurityService on services.
func (s *service) Mount(services *connect.Server) {
	securityv1connect.RegisterSecurityServiceHandler(services, s)
}

// Guards keeps repairing and dismissing findings to the user of an icebath client: a repair changes a setting or a file, and a
// dismissal changes which findings count.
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

// Audit runs every check the profile does not skip and saves the report.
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

// Report returns the profile's last saved report.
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

// Repair runs automatic repairs. The guard (Guards) already held the caller to CanLower.
func (s *service) Repair(ctx context.Context, request *securityv1.RepairRequest) (*securityv1.RepairResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	threshold, err := Threshold(request.GetFailOn())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := strings.Join(append([]string{cfg.Profile()}, request.GetIds()...), "\x00")
	return s.repaired.Once(ctx, scope, id, func() (*securityv1.RepairResponse, error) {
		ctx := ctx
		if id != "" {
			// The first request finishes the repairs it started when its caller goes away, so a repeat reads its answer.
			ctx = context.WithoutCancel(ctx)
		}
		repaired, report, err := s.security.Repair(ctx, cfg, request.GetIds())
		if err != nil {
			return nil, err
		}
		response := &securityv1.RepairResponse{Report: Report(lang.Of(ctx), report, threshold)}
		for _, done := range repaired {
			response.Repaired = append(response.Repaired, &securityv1.Repaired{Id: done.ID, Title: done.Title, Said: done.Said,
				Failure: done.Failure})
		}
		return response, nil
	})
}

// Dismiss dismisses or restores findings. The guard (Guards) already held the caller to CanLower.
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
	if _, unknown := errors.AsType[*security.UnknownError](err); unknown {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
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
			Title: found.Title, About: found.About, Fix: found.Fix, Slash: found.Slash, Setting: found.Setting, Repairs: found.Repairs,
			Dismissed: found.Dismissed, Global: found.Global, CheckTitle: l.Copy("audit:"+found.Check+":title", found.CheckTitle)})
	}
	for _, ran := range report.Checks {
		out.Checks = append(out.Checks, &securityv1.Check{Name: ran.Name, Title: l.Copy("audit:"+ran.Name+":title", ran.Title),
			Looked: ran.Looked, Failure: ran.Failure,
			Skipped: ran.Skipped, Findings: int32(ran.Findings), Global: ran.Global, Online: ran.Online})
	}
	return out
}
