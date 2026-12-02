package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

type service struct {
	server *server.Server
}

// Registers whether icebath is well as a service, which the windows and other programs ask
func Register(host *server.Server) {
	host.Register(&service{server: host})
}

// Asks the server over the connection whether it is well, which a window hands its connections to ask after a stream gone quiet: nil, or
// the refusal it answered with
func Ping(ctx context.Context, conn *connect.Client) error {
	_, err := serverv1connect.NewServerServiceClient(conn).Health(ctx, &serverv1.HealthRequest{})
	return err
}

func (s *service) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, s)
}

func (s *service) Health(ctx context.Context, _ *serverv1.HealthRequest) (*serverv1.HealthResponse, error) {
	health := s.server.Health(ctx)
	response := &serverv1.HealthResponse{Well: health.Well(), Address: health.At}
	if !health.Since.IsZero() {
		response.Since = timestamppb.New(health.Since)
	}
	for _, problem := range health.Problems {
		response.Problems = append(response.Problems, &serverv1.Problem{Name: problem.Name, Title: problem.Title, Why: problem.Why})
	}
	return response, nil
}
