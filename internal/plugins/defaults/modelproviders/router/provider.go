package router

import (
	routerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/router/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := routerconfig.BaseURL
	return []provider.Spec{{
		Name:               routerconfig.Name,
		DisplayName:        routerconfig.Title,
		Description:        "Picks the cheapest capable model for each request",
		SignupURL:          "https://app.router.com/keys",
		BaseURL:            base,
		BaseURLEnv:         routerconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Endpoints:          []provider.Endpoint{{Hosts: []string{httpx.BaseHost(base)}, Mode: provider.ModeCodexResponses}},
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{routerconfig.APIKeyEnv, routerconfig.RouterAPIKeyEnv},
		Aliases:            []string{"ramp-router", "ramp", "router.com"},
		Headers:            map[string]string{"User-Agent": provider.UserAgent("Icebath-Agent")},
		Vision:             true,
		VisionToolMessages: true,
	}}
}
