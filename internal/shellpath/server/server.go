package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	shellpathv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/shellpath/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/shellpath/v1/shellpathv1connect"
)

type service struct {
	shells *shellpath.ShellPath
}

func Register(host *server.Server, sh *shellpath.ShellPath) {
	host.Register(&service{shells: sh})
}

func (s *service) Mount(services *connect.Server) {
	shellpathv1connect.RegisterShellPathServiceHandler(services, s)
}

func (s *service) Report(ctx context.Context, _ *shellpathv1.ReportRequest) (*shellpathv1.ReportResponse, error) {
	report := s.shells.Report(ctx)
	response := &shellpathv1.ReportResponse{Running: report.Running, Settling: report.Settling, Here: !server.Remote(ctx)}
	for _, it := range report.Items {
		response.Items = append(response.Items, &shellpathv1.Item{Group: it.Group, Title: it.Title, Value: it.Value, State: string(it.State),
			Detail: it.Detail, Fix: it.Fix, Repairs: it.Repairs, Key: it.Key, Files: it.Files})
	}
	return response, nil
}

func (s *service) SetUp(ctx context.Context, request *shellpathv1.SetUpRequest) (*shellpathv1.SetUpResponse, error) {
	lines, running, err := s.shells.SetUp(ctx, request.GetFiles())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	response := &shellpathv1.SetUpResponse{Running: running}
	for _, line := range lines {
		response.Lines = append(response.Lines, &shellpathv1.Line{Text: line.Text, State: string(line.State)})
	}
	return response, nil
}
