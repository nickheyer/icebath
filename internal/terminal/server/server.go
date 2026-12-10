package server

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

type service struct {
	config   *config.Config
	terminal *terminal.Terminal
}

func Register(host *server.Server, cfg *config.Config, t *terminal.Terminal) {
	host.Register(&service{config: cfg, terminal: t})
}

func (s *service) Mount(services *connect.Server) {
	terminalv1connect.RegisterProcessServiceHandler(services, s)
	terminalv1connect.RegisterBackendServiceHandler(services, s)
	terminalv1connect.RegisterSudoServiceHandler(services, s)
}

// List returns processes belonging to the requested profile (or the active/window profile when omitted), excluding processes from other profiles even within the same session.
func (s *service) List(ctx context.Context, request *terminalv1.ListRequest) (*terminalv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &terminalv1.ListResponse{}
	if id := request.GetId(); id != "" {
		if view, ok := s.terminal.Jobs.Find(cfg, id); ok {
			response.Processes = append(response.Processes, process(view))
		}
		return response, nil
	}
	for _, view := range s.terminal.Jobs.Views(request.GetSessionId()) {
		if view.Profile == cfg.Profile() {
			response.Processes = append(response.Processes, process(view))
		}
	}
	return response, nil
}

// process converts a terminal job view to its protobuf representation.
func process(view terminal.View) *terminalv1.Process {
	p := &terminalv1.Process{
		Id:               view.ID,
		Command:          view.Command,
		SessionId:        view.Session,
		Profile:          view.Profile,
		Status:           view.Status,
		CompletionReason: view.Reason,
		UptimeSeconds:    int64(time.Since(view.Started).Seconds()),
		OutputTail:       view.Tail,
		Cwd:              view.Cwd,
		Pid:              int32(view.Pid),
	}
	if view.Code != nil {
		p.HasExitCode, p.ExitCode = true, int32(*view.Code)
	}
	if !view.Ended.IsZero() {
		p.UptimeSeconds = int64(view.Ended.Sub(view.Started).Seconds())
		p.SinceExitSeconds = int64(time.Since(view.Ended).Seconds())
	}
	return p
}

// Kill terminates the matching process for the target profile across any session, matching /processes kill.
func (s *service) Kill(ctx context.Context, request *terminalv1.KillRequest) (*terminalv1.KillResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view, ok := s.terminal.Jobs.Find(cfg, request.GetId())
	if !ok {
		return &terminalv1.KillResponse{Status: "not_found", Error: "No background process found with ID " + request.GetId() + "."}, nil
	}
	report := s.terminal.Jobs.Kill(ctx, cfg, "", view.ID, "process.kill", false)
	return &terminalv1.KillResponse{Status: report.Status, Error: report.Error}, nil
}

// Stop terminates all running processes in the given session for the requested profile.
func (s *service) Stop(ctx context.Context, request *terminalv1.StopRequest) (*terminalv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &terminalv1.StopResponse{Killed: int32(s.terminal.Jobs.KillIn(ctx, cfg.Profile(), request.GetSessionId()))}, nil
}
