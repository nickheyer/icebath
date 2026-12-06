package openainative

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// codex is the provider kind with the sign-in that the Codex Responses transport uses.
const codex = "openai"

// unsupported is the client-side search answer, used only when the transport could not send web_search to OpenAI.
const unsupported = "openai-native declares OpenAI's server-side web_search tool, which cannot run as a client-side search and requires the " +
	"Codex Responses transport (provider openai with ChatGPT sign-in). For client-side search, ask the user to pick Firecrawl or another service in /web."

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
		About: "Search that OpenAI runs, with your ChatGPT or Codex sign-in",
		Plans: []web.Plan{{
			Title:  "With your sign-in",
			Badge:  "built in · search only",
			About:  "Needs a ChatGPT or Codex sign-in, and another service to read pages",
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
