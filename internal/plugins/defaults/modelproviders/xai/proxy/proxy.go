package proxy

import (
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/proxy"
)

type upstreams struct{}

func Register(registry *proxy.Registry) {
	registry.Register(upstreams{})
}

// Upstreams offers the Grok account sign-in to the sign-in proxy. The xAI account pool signs each request, renewing a due token and
// moving to another account when xAI refuses one.
func (upstreams) Upstreams() []proxy.Upstream {
	return []proxy.Upstream{{Name: xaiconfig.Name, Title: "Grok account", About: "Your xAI sign-in with SuperGrok",
		Provider: xaiconfig.Name, Auth: provider.AuthOAuth,
		// The OpenAI-compatible paths xAI serves, responses included because the xAI provider speaks that format.
		Paths: []string{"/responses", "/chat/completions", "/completions", "/embeddings", "/models"}}}
}
