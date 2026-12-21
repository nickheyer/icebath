package server

import (
	"context"
	"errors"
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
	windows  *server.Windows
}

func Register(host *server.Server, cfg *config.Config, t *terminal.Terminal) {
	host.Register(&service{config: cfg, terminal: t, windows: host.Windows})
}

func (s *service) Mount(services *connect.Server) {
	terminalv1connect.RegisterProcessServiceHandler(services, s)
	terminalv1connect.RegisterBackendServiceHandler(services, s)
	terminalv1connect.RegisterSudoServiceHandler(services, s)
}

// Guards keeps choosing where commands run to the user, as writing the same setting through ConfigService.Set is: it moves the agent's
// commands into or out of a sandbox, which decides what they can reach and which approval rules apply. An agent process never calls it,
// and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{terminalv1connect.BackendServiceUseProcedure: server.CanLower}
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
	if session := request.GetSessionId(); session != "" {
		// A session's processes include those started before a compression and those of its subagents.
		for _, view := range s.terminal.Jobs.Family(cfg, session) {
			response.Processes = append(response.Processes, process(view))
		}
		return response, nil
	}
	for _, view := range s.terminal.Jobs.Views("") {
		if view.Of(cfg) {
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

// Follow streams a background process's output from the requested offset until the process ends, the agent asks clients to stop
// showing it, or the client disconnects.
func (s *service) Follow(ctx context.Context, request *terminalv1.FollowRequest, stream terminalv1connect.ProcessServiceFollowServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	err = s.terminal.Jobs.Follow(ctx, cfg, request.GetId(), request.GetOffset(), func(event terminal.Streamed) error {
		response := &terminalv1.FollowResponse{Offset: event.Offset, Truncated: event.Truncated}
		switch {
		case event.Closed != nil:
			response.Event = &terminalv1.FollowResponse_Closed{Closed: process(*event.Closed)}
		case event.Hidden != nil:
			response.Event = &terminalv1.FollowResponse_Hidden{Hidden: process(*event.Hidden)}
		default:
			response.Event = &terminalv1.FollowResponse_Output{Output: event.Output}
		}
		return stream.Send(response)
	})
	if missing, ok := errors.AsType[*terminal.NoProcessError](err); ok {
		return connect.NewError(connect.CodeNotFound, missing.Error())
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Stop terminates all running processes of the given session for the requested profile, including those started before a compression
// and those of its subagents.
func (s *service) Stop(ctx context.Context, request *terminalv1.StopRequest) (*terminalv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	session := request.GetSessionId()
	if session == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the session whose background processes should stop.")
	}
	return &terminalv1.StopResponse{Killed: int32(s.terminal.Jobs.KillFamily(ctx, cfg, session, "process.stop", false))}, nil
}
