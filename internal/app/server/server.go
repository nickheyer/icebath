// Package server serves non-config terminal app data such as custom profile styles.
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

// Profile subdirectory containing custom YAML style files.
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

// Skins returns all YAML style files from the profile's styles directory.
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
