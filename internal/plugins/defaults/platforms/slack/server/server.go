package server

import (
	"context"
	"encoding/json"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	slackgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath/v2/internal/server"
	slackv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/slack/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/slack/v1/slackv1connect"
)

type service struct {
	config *config.Config
	apps   *gateway.Registry
}

// Register registers the Slack setup service. apps is the chat app registry whose gateway lists the commands the manifest offers.
func Register(registry *server.Registry, cfg *config.Config, apps *gateway.Registry) {
	registry.Register(&service{config: cfg, apps: apps})
}

func (s *service) Mount(services *connect.Server) {
	slackv1connect.RegisterSlackServiceHandler(services, s)
}

// Manifest returns the slash command portion of the Slack app manifest for the profile's commands.
func (s *service) Manifest(ctx context.Context, request *slackv1.ManifestRequest) (*slackv1.ManifestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	manifest, err := slackgateway.ManifestFor(ctx, cfg, s.apps, request.GetRequestUrl())
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	written, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Could not write the Slack manifest. Try again.")
	}
	out := &slackv1.ManifestResponse{ManifestJson: string(written), LeftOut: manifest.Left}
	for _, entry := range manifest.Features.Slashes {
		out.Commands = append(out.Commands, &slackv1.SlashCommand{Name: entry.Command[1:], Description: entry.Description,
			Usage: entry.Usage})
	}
	return out, nil
}
