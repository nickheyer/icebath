package server

import (
	"context"
	"errors"
	"path/filepath"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	installv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1/installv1connect"
)

type service struct {
	host   *server.Server
	daemon *install.Daemon
	config *config.Config
	// Answers to the requests that carried a request ID. Remove and Restart may end this server, so the ledger holds theirs on disk too.
	ledger    ledger
	removed   server.Receipts[*installv1.RemoveResponse]
	restarted server.Receipts[*installv1.RestartResponse]
	minted    server.Receipts[*installv1.TicketResponse]
}

// Register serves the background service of the daemon's settings folder to clients of host.
func Register(host *server.Server, d *install.Daemon, cfg *config.Config) {
	host.Register(&service{host: host, daemon: d, config: cfg, ledger: ledger{path: filepath.Join(d.Dir(), "service", "requests.json")}})
}

func (s *service) Mount(services *connect.Server) {
	installv1connect.RegisterDaemonServiceHandler(services, s)
}

// unit converts a service definition for clients.
func unit(u install.Unit) *installv1.Unit {
	return &installv1.Unit{Kind: u.Kind, Name: u.Name, Scope: u.Scope, File: u.File, Program: u.Program, Account: u.Account, State: u.State,
		Enabled: u.Enabled, Owned: u.Owned, Said: u.Said(), Stale: u.Stale(), Lingers: u.Lingers, Manual: u.Manual, Arguments: u.Arguments}
}

func (s *service) Report(ctx context.Context, _ *installv1.ReportRequest) (*installv1.ReportResponse, error) {
	report := Look(ctx, s.host, s.daemon, s.config)
	seen := report.Runtime
	response := &installv1.ReportResponse{Available: report.Backend != "", Backend: report.Backend, Unavailable: report.Unavailable,
		Notes: report.Notes, Here: server.Local(ctx), WindowsServiceSession: report.SessionZero, Serving: report.Serving,
		ManagedBy: report.Managed, Working: report.Working,
		Runtime: &installv1.Runtime{State: seen.State, Instance: seen.Instance, Pid: int64(seen.PID), Version: seen.Version,
			Commit: seen.Commit, Address: seen.Address, Supervisor: seen.Supervisor, Profiles: seen.Profiles,
			Protocol: int32(seen.Protocol), UpdatePaused: report.UpdatePaused}}
	if !seen.Since.IsZero() {
		response.Runtime.Since = timestamppb.New(seen.Since)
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
	observed := report.Observed
	response.Observed = &installv1.Observed{State: observed.State, Reason: observed.Reason, Detail: report.Detail, Action: report.Action,
		Instance: observed.Identity.Instance, Pid: int64(observed.Identity.PID), Version: observed.Identity.Version,
		Commit: observed.Identity.Commit, Address: observed.Identity.Address, Embedded: observed.Identity.Embedded,
		Outdated: observed.Outdated(), Protocol: int32(observed.Identity.Protocol)}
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

// changing refuses a change to the background service asked from anywhere but this computer, and then holds it to CanLower: each change
// starts or stops the server of the settings folder, which a client nothing proves the user started does only after /confirm. Remove and
// Restart hold it the same way inside the work of their request ID.
func changing(ctx context.Context) error {
	if !server.Here(ctx) {
		return connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	return server.Demand(ctx, server.CanLower, "")
}

func (s *service) Install(ctx context.Context, request *installv1.InstallRequest) (*installv1.InstallResponse, error) {
	if err := changing(ctx); err != nil {
		return nil, err
	}
	result, err := outcome(s.daemon.Install(ctx, request.GetStart(), request.GetBoot(), request.GetManual()))
	if err != nil {
		return nil, err
	}
	return &installv1.InstallResponse{Outcome: result}, nil
}

func (s *service) Remove(ctx context.Context, request *installv1.RemoveRequest) (*installv1.RemoveResponse, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, ErrElsewhere.Error())
	}
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.removed, s.asker(ctx), id, func() (*installv1.RemoveResponse, error) {
		// Held inside the work of the request ID, so a request sent again after the removal ran gets its answer without a second /confirm.
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
		result, err := outcome(s.daemon.Remove(lasting(ctx, id)))
		if err != nil {
			return nil, err
		}
		return &installv1.RemoveResponse{Outcome: result}, nil
	})
}

func (s *service) Start(ctx context.Context, _ *installv1.StartRequest) (*installv1.StartResponse, error) {
	if err := changing(ctx); err != nil {
		return nil, err
	}
	result, err := outcome(s.daemon.Start(ctx))
	if err != nil {
		return nil, err
	}
	return &installv1.StartResponse{Outcome: result}, nil
}

func (s *service) Stop(ctx context.Context, request *installv1.StopRequest) (*installv1.StopResponse, error) {
	if err := changing(ctx); err != nil {
		return nil, err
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
	id := request.GetRequestId()
	return once(ctx, &s.ledger, &s.restarted, s.asker(ctx), id, func() (*installv1.RestartResponse, error) {
		// Held inside the work of the request ID, so a request sent again after the restart ran gets its answer without a second /confirm.
		if err := server.Demand(ctx, server.CanLower, ""); err != nil {
			return nil, err
		}
		if !request.GetInterrupt() {
			if err := s.daemon.Interrupts(ctx, true); err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
			}
		}
		result, err := outcome(s.daemon.Restart(lasting(ctx, id)))
		if err != nil {
			return nil, err
		}
		return &installv1.RestartResponse{Outcome: result}, nil
	})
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
	// A minted ticket is a credential, so its answer is kept in memory alone, never on disk.
	return s.minted.Once(ctx, minter(ctx, cfg, request), request.GetRequestId(), func() (*installv1.TicketResponse, error) {
		answer, err := Ticket(ctx, s.host, s.config, s.daemon.Dir(), request.GetPurpose(), request.Profile, cfg.Profile())
		if refusal, ok := errors.AsType[*TicketError](err); ok {
			code := map[string]connect.Code{TicketUnsupported: connect.CodeInvalidArgument, TicketInvalid: connect.CodeInvalidArgument,
				TicketUnknown: connect.CodeNotFound, TicketUnserved: connect.CodeFailedPrecondition,
				TicketDenied: connect.CodePermissionDenied, TicketUnavailable: connect.CodeUnavailable}[refusal.Code]
			return nil, connect.NewError(code, refusal.Message)
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error())
		}
		return &installv1.TicketResponse{Ticket: answer.Ticket, ExpiresInSeconds: int32(answer.Expires), Profile: answer.Profile,
			Instance: answer.Instance}, nil
	})
}
