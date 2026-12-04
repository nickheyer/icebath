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

// Lists the processes of the profile the request names, its window's for a request that names none, otherwise the one in use. A session's
// process of another profile, such as one started before its session moved there, is not listed, so processes run for one profile stay out
// of reach of a window of another on a shared server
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

// A background process as the service answers it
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

// Kills the process of the profile in whichever of its sessions it runs, as /processes kill does
func (s *service) Kill(ctx context.Context, request *terminalv1.KillRequest) (*terminalv1.KillResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	view, ok := s.terminal.Jobs.Find(cfg, request.GetId())
	if !ok {
		return &terminalv1.KillResponse{Status: "not_found", Error: "There is no background process with the ID " + request.GetId() + "."}, nil
	}
	report := s.terminal.Jobs.Kill(ctx, cfg, "", view.ID, "process.kill", false)
	return &terminalv1.KillResponse{Status: report.Status, Error: report.Error}, nil
}

// Stops the running processes of the session that run for the profile the request names, its window's for a request that names none,
// otherwise the one in use, as the processes screen stops those of one session
func (s *service) Stop(ctx context.Context, request *terminalv1.StopRequest) (*terminalv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &terminalv1.StopResponse{Killed: int32(s.terminal.Jobs.KillIn(ctx, cfg.Profile(), request.GetSessionId()))}, nil
}
