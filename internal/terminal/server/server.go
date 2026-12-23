package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

type service struct {
	config   *config.Config
	terminal *terminal.Terminal
	windows  *server.Windows
	// Answers of the requests that carried a request ID
	killed   server.Receipts[*terminalv1.KillResponse]
	stopped  server.Receipts[*terminalv1.StopResponse]
	answered server.Receipts[*terminalv1.AnswerSudoResponse]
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

// List returns the processes of the requested profile (the connection's profile, then the active one, when omitted), never those of
// another profile, even within the same session.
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
	for _, view := range s.listed(cfg, request.GetSessionId()) {
		response.Processes = append(response.Processes, process(view))
	}
	return response, nil
}

// listed returns the processes of cfg's profile, or of session when it is not empty. A session's processes include those started before
// a compression and those of its subagents.
func (s *service) listed(cfg *config.Config, session string) []terminal.View {
	if session != "" {
		return s.terminal.Jobs.Family(cfg, session)
	}
	var views []terminal.View
	for _, view := range s.terminal.Jobs.Views("") {
		if view.Of(cfg) {
			views = append(views, view)
		}
	}
	return views
}

// Watch streams the changes of the process list of a profile or a session (see WatchRequest). It reads the list again each time the
// jobs signal a change and sends only what differs from what the client was last told, so a burst of changes costs one read and a
// process that starts and ends between two reads is still told as started and then ended.
func (s *service) Watch(ctx context.Context, request *terminalv1.WatchRequest, stream terminalv1connect.ProcessServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	// Signals start before the first read, so a change that lands between the two still wakes the stream.
	changed, stop := s.terminal.Jobs.Watching()
	defer stop()
	known := map[string]terminal.View{}
	for first := true; ; first = false {
		views := s.listed(cfg, request.GetSessionId())
		current := make(map[string]terminal.View, len(views))
		var events []*terminalv1.WatchResponse
		for _, view := range views {
			current[view.ID] = view
			events = append(events, told(known, view)...)
		}
		for _, id := range slices.Sorted(maps.Keys(known)) {
			if _, kept := current[id]; !kept {
				events = append(events, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Removed{Removed: process(known[id])}})
			}
		}
		if first {
			events = append(events, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Listed{Listed: true}})
		}
		for _, event := range events {
			if err := stream.Send(event); err != nil {
				// A client that left ends the stream as a disconnect, not as a failure.
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
		known = current
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

// told returns the events that tell a client view, given what it was told before (known): a start, an end, a move to another session,
// a closed live view, or nothing when nothing changed.
func told(known map[string]terminal.View, view terminal.View) []*terminalv1.WatchResponse {
	was, seen := known[view.ID]
	var out []*terminalv1.WatchResponse
	switch {
	case !seen:
		out = append(out, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Started{Started: process(view)}})
	case was.Session != view.Session:
		out = append(out, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Moved{Moved: process(view)}})
	}
	if view.Status != "running" && (!seen || was.Status == "running") {
		out = append(out, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Ended{Ended: process(view)}})
	}
	if seen && view.Hides > was.Hides {
		out = append(out, &terminalv1.WatchResponse{Event: &terminalv1.WatchResponse_Hidden{Hidden: process(view)}})
	}
	return out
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
	return s.killed.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*terminalv1.KillResponse, error) {
		view, ok := s.terminal.Jobs.Find(cfg, request.GetId())
		if !ok {
			return &terminalv1.KillResponse{Status: "not_found", Error: "No background process found with ID " + request.GetId() + "."}, nil
		}
		// A kill once begun runs to its end, so a request sent again after a lost connection reads how it ended.
		report := s.terminal.Jobs.Kill(context.WithoutCancel(ctx), cfg, "", view.ID, "process.kill", false)
		return &terminalv1.KillResponse{Status: report.Status, Error: report.Error}, nil
	})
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
	return s.stopped.Once(ctx, cfg.Profile()+"\x00"+session, request.GetRequestId(), func() (*terminalv1.StopResponse, error) {
		// The kills once begun run to their end, so a request sent again after a lost connection reads how many stopped.
		killed := s.terminal.Jobs.KillFamily(context.WithoutCancel(ctx), cfg, session, "process.stop", false)
		return &terminalv1.StopResponse{Killed: int32(killed)}, nil
	})
}
