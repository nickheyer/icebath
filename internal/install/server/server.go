package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/server"
	installv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/install/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/install/v1/installv1connect"
)

type service struct {
	daemon *install.Daemon
	config *config.Config
}

// Register serves the background service of the daemon's settings folder to clients of host.
func Register(host *server.Server, d *install.Daemon, cfg *config.Config) {
	host.Register(&service{daemon: d, config: cfg})
}

func (s *service) Mount(services *connect.Server) {
	installv1connect.RegisterDaemonServiceHandler(services, s)
}

// unit converts a service definition for clients.
func unit(u install.Unit) *installv1.Unit {
	return &installv1.Unit{Kind: u.Kind, Name: u.Name, Scope: u.Scope, File: u.File, Program: u.Program, Account: u.Account, State: u.State,
		Enabled: u.Enabled, Owned: u.Owned, Said: u.Said(), Stale: u.Stale(), Lingers: u.Lingers, Manual: u.Manual}
}

func (s *service) Report(ctx context.Context, _ *installv1.ReportRequest) (*installv1.ReportResponse, error) {
	report := Look(ctx, s.daemon, s.config)
	seen, here := report.Runtime, install.Running()
	response := &installv1.ReportResponse{Available: report.Backend != "", Backend: report.Backend, Unavailable: report.Unavailable,
		Notes: report.Notes, Here: !server.Remote(ctx), WindowsServiceSession: report.SessionZero, Serving: report.Serving,
		ManagedBy: report.Managed, Working: report.Working,
		Runtime: &installv1.Runtime{State: seen.State, Reason: seen.Reason, Detail: report.Detail, Action: report.Action,
			Instance: seen.Identity.Instance, Pid: int64(seen.Identity.PID), Version: seen.Identity.Version, Commit: seen.Identity.Commit,
			Address: seen.Identity.Address, Supervisor: seen.Identity.Supervisor, Profiles: seen.Identity.Profiles,
			Protocol: int32(seen.Identity.Protocol), UpdatePaused: seen.UpdatePaused, AskedVersion: here.Version, AskedCommit: here.Commit,
			Outdated: seen.Outdated()}}
	if !seen.Identity.Since.IsZero() {
		response.Runtime.Since = timestamppb.New(seen.Identity.Since)
	}
	if report.Installed {
		response.Unit = unit(report.Unit)
	}
	if report.Refusal != nil {
		response.Refusal, response.RefusalCode = report.Refusal.Said, report.Refusal.Code
	}
	for _, parked := range report.Parked {
		response.Parked = append(response.Parked, &installv1.Parked{Profile: parked.Profile, Why: parked.Why})
	}
	return response, nil
}

// outcome converts the result of a change, turning a refusal into the error a client reads.
func outcome(u install.Unit, lines []string, err error) (*installv1.Outcome, error) {
	if err != nil {
		code := connect.CodeFailedPrecondition
		if refusal, ok := errors.AsType[*install.Refusal](err); ok && refusal.Code == install.ServiceCommandFailed {
			code = connect.CodeUnavailable
		}
		return nil, connect.NewError(code, err.Error())
	}
	result := &installv1.Outcome{Lines: lines}
	if u.Kind != "" {
		result.Unit = unit(u)
	}
	return result, nil
}

func (s *service) Install(ctx context.Context, request *installv1.InstallRequest) (*installv1.InstallResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	result, err := outcome(s.daemon.Install(ctx, request.GetStart(), request.GetBoot(), request.GetManual()))
	if err != nil {
		return nil, err
	}
	return &installv1.InstallResponse{Outcome: result}, nil
}

func (s *service) Remove(ctx context.Context, _ *installv1.RemoveRequest) (*installv1.RemoveResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	result, err := outcome(s.daemon.Remove(ctx))
	if err != nil {
		return nil, err
	}
	return &installv1.RemoveResponse{Outcome: result}, nil
}

func (s *service) Start(ctx context.Context, _ *installv1.StartRequest) (*installv1.StartResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	result, err := outcome(s.daemon.Start(ctx))
	if err != nil {
		return nil, err
	}
	return &installv1.StartResponse{Outcome: result}, nil
}

func (s *service) Stop(ctx context.Context, request *installv1.StopRequest) (*installv1.StopResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	if !request.GetInterrupt() {
		if err := s.daemon.Interrupts(ctx, false); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	}
	result, err := outcome(s.daemon.Stop(ctx))
	if err != nil {
		return nil, err
	}
	return &installv1.StopResponse{Outcome: result}, nil
}

func (s *service) Restart(ctx context.Context, request *installv1.RestartRequest) (*installv1.RestartResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	if !request.GetInterrupt() {
		if err := s.daemon.Interrupts(ctx, true); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	}
	result, err := outcome(s.daemon.Restart(ctx))
	if err != nil {
		return nil, err
	}
	return &installv1.RestartResponse{Outcome: result}, nil
}

func (s *service) Purposes(context.Context, *installv1.PurposesRequest) (*installv1.PurposesResponse, error) {
	return &installv1.PurposesResponse{Protocol: TicketProtocol, Purposes: TicketPurposes, ExpiresInSeconds: TicketSeconds,
		WindowsServiceSession: install.SessionZero()}, nil
}

func (s *service) Ticket(ctx context.Context, request *installv1.TicketRequest) (*installv1.TicketResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	answer, err := Ticket(ctx, s.config, s.daemon.Dir(), request.GetPurpose(), request.Profile, cfg.Profile())
	if refusal, ok := errors.AsType[*TicketError](err); ok {
		code := map[string]connect.Code{TicketUnsupported: connect.CodeInvalidArgument, TicketInvalid: connect.CodeInvalidArgument,
			TicketUnknown: connect.CodeNotFound, TicketUnserved: connect.CodeFailedPrecondition, TicketDenied: connect.CodePermissionDenied,
			TicketUnavailable: connect.CodeUnavailable}[refusal.Code]
		return nil, connect.NewError(code, refusal.Message)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return &installv1.TicketResponse{Ticket: answer.Ticket, ExpiresInSeconds: int32(answer.Expires), Profile: answer.Profile,
		Instance: answer.Instance}, nil
}
