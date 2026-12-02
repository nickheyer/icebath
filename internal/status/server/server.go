package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config *config.Config
	status *status.Status
}

func Register(host *server.Server, cfg *config.Config, su *status.Status) {
	host.Register(&service{config: cfg, status: su})
}

func (s *service) Mount(services *connect.Server) {
	statusv1connect.RegisterStatusServiceHandler(services, s)
}

// Depth of a report each depth of the service stands for
var depths = map[statusv1.Depth]status.Depth{
	statusv1.Depth_DEPTH_UNSPECIFIED: status.Brief,
	statusv1.Depth_DEPTH_FULL:        status.Full,
	statusv1.Depth_DEPTH_DEEP:        status.Deep,
}

var marks = map[status.Mark]statusv1.Mark{
	status.Plain: statusv1.Mark_MARK_UNSPECIFIED,
	status.Good:  statusv1.Mark_MARK_GOOD,
	status.Off:   statusv1.Mark_MARK_OFF,
	status.Warn:  statusv1.Mark_MARK_WARN,
	status.Bad:   statusv1.Mark_MARK_BAD,
}

func (s *service) Report(ctx context.Context, request *statusv1.ReportRequest) (*statusv1.ReportResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	form := status.Ends
	if request.GetHidden() {
		form = status.Set
	}
	report := s.status.Report(ctx, cfg, depths[request.GetDepth()], form, request.GetSection())
	response := &statusv1.ReportResponse{Late: int32(report.Late), Broken: int32(report.Broken), Left: report.Left(),
		Read: timestamppb.New(report.Read)}
	said := lang.Of(ctx)
	for _, section := range report.Sections {
		response.Sections = append(response.Sections, &statusv1.Section{Name: section.Name,
			Title: said.Copy("report:"+section.Name+":title", section.Title), Rows: rows(section.Rows)})
	}
	return response, nil
}

// Rows as the service carries them, the secrets already shown in the form the report was asked in
func rows(in []status.Row) []*statusv1.Row {
	out := make([]*statusv1.Row, len(in))
	for i, row := range in {
		out[i] = &statusv1.Row{Label: row.Label, Value: row.Value, Mark: marks[row.Mark], Notes: row.Notes, Rows: rows(row.Rows)}
	}
	return out
}

func (s *service) Dump(ctx context.Context, request *statusv1.DumpRequest) (*statusv1.DumpResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &statusv1.DumpResponse{Text: s.status.Dump(ctx, cfg, request.GetKeys())}, nil
}
