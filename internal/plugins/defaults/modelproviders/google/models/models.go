package models

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/models"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// lister fetches models for the active Google account type (AI Studio, Code Assist, Antigravity, or Vertex AI).
type lister struct{}

func Register(registry *models.Registry) {
	registry.Register(lister{})
}

func (lister) Kinds() []string {
	return []string{googleconfig.Name}
}

func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	switch env.Route.Auth {
	case provider.AuthOAuth:
		return listAssist(ctx, env)
	case provider.AuthGCPOAuth:
		return listVertex(ctx, env)
	default:
		return listStudio(ctx, env)
	}
}

func text(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
