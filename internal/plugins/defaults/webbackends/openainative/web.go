package openainative

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// codex is the provider ID used for ChatGPT/Codex OAuth credentials.
const codex = "openai"

// unsupported is returned if client-side search runs instead of server-side web_search.
const unsupported = "openai-native declares OpenAI's server-side web_search tool, which cannot run as a client-side search and requires the " +
	"Codex Responses transport (openai provider with ChatGPT sign-in). For client-side search, pick Firecrawl or another provider in /web."

type backends struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

func registerWeb(registry *web.Registry, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(backends{providers, creds})
}

func (b backends) Backends(*config.Config) []web.Backend {
	return []web.Backend{{
		Name:  "openai-native",
		Title: "OpenAI web search",
		About: "Server-side OpenAI web search using your ChatGPT or Codex sign-in",
		Plans: []web.Plan{{
			Title:  "With your sign-in",
			Badge:  "built in · search only",
			About:  "Requires ChatGPT or Codex sign-in and a separate extraction provider",
			Prompt: "ChatGPT or Codex sign-in",
			SignIn: codex,
		}},
		Search: func(context.Context, *config.Config, string, int) (*web.Results, error) {
			return web.Failed(unsupported), nil
		},
		Ready: func(cfg *config.Config) bool {
			_, ok := web.ViewCredentialAuth(b.providers, b.creds, cfg, codex, provider.AuthOAuth)
			return ok
		},
	}}
}
