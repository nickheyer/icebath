// Package server serves the data that the terminal app reads from the server besides the settings, such as the styles that a profile keeps
package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
)

// Profile subfolder that contains the profile styles, one YAML file for each style
const stylesFolder = "styles"

type service struct {
	config *config.Config
}

func Register(host *server.Server, cfg *config.Config) {
	host.Register(&service{config: cfg})
}

func (s *service) Mount(services *connect.Server) {
	appv1connect.RegisterAppServiceHandler(services, s)
}

// Skins returns the style files in the profile styles folder, each named after its file name without the extension
func (s *service) Skins(ctx context.Context, request *appv1.SkinsRequest) (*appv1.SkinsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	files, _ := filepath.Glob(filepath.Join(cfg.ProfileDir(cfg.Profile()), stylesFolder, "*.yaml"))
	response := &appv1.SkinsResponse{}
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil {
			response.Skins = append(response.Skins, &appv1.Skin{Name: strings.TrimSuffix(filepath.Base(file), ".yaml"), Data: data})
		}
	}
	return response, nil
}
