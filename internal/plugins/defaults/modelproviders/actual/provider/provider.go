package provider

import (
	actualconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := actualconfig.BaseURL
	return []provider.Spec{{
		Name:               actualconfig.Name,
		Shape:              shape,
		DisplayName:        actualconfig.Title,
		Description:        "Actual Computer models or a self-hosted server",
		SignupURL:          "https://actual.inc",
		BaseURL:            base,
		BaseURLEnv:         actualconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(NormalizeBaseURL(base)),
		Mode:               provider.ModeChatCompletions,
		Endpoints:          []provider.Endpoint{{Hosts: []string{httpx.BaseHost(base)}, Mode: provider.ModeChatCompletions}},
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{actualconfig.APIKeyEnv},
		Aliases:            []string{"actual-computer", "actualcomputer", "aci"},
		VisionToolMessages: true,
	}}
}
