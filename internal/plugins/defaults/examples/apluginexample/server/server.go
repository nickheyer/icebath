package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	apluginexampleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	apluginexamplev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/apluginexample/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/apluginexample/v1/apluginexamplev1connect"
)

type service struct {
	config *config.Config
}

func Register(registry *server.Registry, cfg *config.Config) {
	registry.Register(&service{config: cfg})
}

func (s *service) Mount(services *connect.Server) {
	apluginexamplev1connect.RegisterExampleServiceHandler(services, s)
}

// The greeting of the profile the window works on, as the settings write it: what the command prints and the screen shows, so a ${NAME}
// in it is shown as it is written and never as the value of the variable it names
func (s *service) Greet(ctx context.Context, _ *apluginexamplev1.GreetRequest) (*apluginexamplev1.GreetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	return &apluginexamplev1.GreetResponse{Greeting: cast.ToString(cfg.Written(apluginexampleconfig.Greeting))}, nil
}
