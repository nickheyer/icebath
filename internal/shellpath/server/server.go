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
	// The report describes the shells of the computer that runs icebath, and here tells the client whether it runs there too: in this
	// process, or as a local program with a ticket from the control channel (server.Local), as a terminal attached to the background
	// server does.
	response := &shellpathv1.ReportResponse{Running: report.Running, Settling: report.Settling, Here: server.Local(ctx)}
	for _, it := range report.Items {
		response.Items = append(response.Items, &shellpathv1.Item{Group: it.Group, Title: it.Title, Value: it.Value, State: string(it.State),
			Detail: it.Detail, Fix: it.Fix, Repairs: it.Repairs, Key: it.Key, Files: it.Files})
	}
	return response, nil
}

func (s *service) SetUp(ctx context.Context, request *shellpathv1.SetUpRequest) (*shellpathv1.SetUpResponse, error) {
	// Setting up the shell path edits the shell startup files and the user PATH of the computer that runs icebath, which belong to no
	// profile, so a connection held to one profile is refused (server.Scoped). A client connected for every profile sets it up wherever
	// it runs, as the report it reads describes that computer.
	if _, scoped := server.Scoped(ctx); scoped {
		return nil, connect.NewError(connect.CodePermissionDenied, "The shell path is set up for every profile on the computer that runs "+
			"icebath, so only an icebath client connected for every profile can set it up.")
	}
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
