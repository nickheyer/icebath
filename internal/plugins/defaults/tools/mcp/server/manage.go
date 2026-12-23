package server

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect/v2"

	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/server"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

func (s *service) Add(ctx context.Context, request *mcpv1.AddRequest, stream mcpv1connect.McpServiceAddServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	adding := mcptools.Adding{Name: request.GetName(), Entry: request.GetEntry(), Command: request.GetCommand(), Args: request.GetArgs(),
		Env: request.GetEnv(), URL: request.GetUrl(), Auth: request.GetAuth(), Token: request.GetToken(), Values: request.GetValues(),
		ConnectTimeout: time.Duration(request.GetConnectTimeout() * float64(time.Second)), Replace: request.GetReplace(),
		KeepWhenUnreachable: request.GetKeepWhenUnreachable(), Include: request.GetInclude(), Flow: request.GetFlow(),
		ClientRedirect: request.GetClientRedirect()}
	var told error
	added := s.manager.Add(ctx, cfg, adding, func(signin *mcptools.Signin) {
		event := &mcpv1.LoginEvent{Id: signin.ID}
		if link, code, err := signin.Prepared(ctx); err == nil && link != "" {
			event.Link, event.Code, event.Redirect, event.Note = link, code, signin.Login.Redirect(), signin.Login.Note()
		}
		// A client that cannot hear the sign-in cannot finish it, so the add is canceled and undone.
		if told = stream.Send(&mcpv1.AddEvent{Event: &mcpv1.AddEvent_Login{Login: event}}); told != nil {
			signin.Cancel(told)
		}
	})
	if told != nil {
		return told
	}
	return stream.Send(&mcpv1.AddEvent{Event: &mcpv1.AddEvent_Done{Done: &mcpv1.AddDone{Added: added.Added, Name: added.Name,
		Error: added.Error, Issues: added.Issues, Class: added.Class, Missing: specs(added.Missing), Notice: added.Notice,
		Tools: int32(added.Tools), Enabled: added.Enabled}}})
}

func (s *service) SetTools(ctx context.Context, request *mcpv1.SetToolsRequest) (*mcpv1.SetToolsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, err := s.manager.SetTools(ctx, cfg, request.GetName(), request.GetTools())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	on := 0
	for _, tool := range listed {
		if tool.On {
			on++
		}
	}
	return &mcpv1.SetToolsResponse{On: int32(on), Total: int32(len(listed)), Tools: summaries(listed)}, nil
}

func (s *service) Reconnect(ctx context.Context, request *mcpv1.ReconnectRequest) (*mcpv1.ReconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	issues, err := s.manager.Reconnect(cfg, request.GetName(), mcptools.Reconnecting{Way: request.GetWay(), Command: request.GetCommand(),
		Args: request.GetArgs(), URL: request.GetUrl()})
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	response := &mcpv1.ReconnectResponse{Issues: issues}
	if len(issues) == 0 {
		_, statuses := s.manager.Listing(cfg)
		if at := slices.IndexFunc(statuses, func(status mcptools.Status) bool { return status.Name == request.GetName() }); at >= 0 {
			response.Server = redacted(shown(cfg, statuses[at]))
		}
	}
	return response, nil
}
