package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: webconfig.Key,
		Title:  "Parallel",
		About:  "Agent search and page retrieval with free access limits",
		Order:  50,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Parallel API key.",
				Help: "Get a key at parallel.ai. Keyless searches are free with rate limits.", Default: "",
				Env: []string{"PARALLEL_API_KEY"}, Secret: true},
			{Key: SearchMode, Title: "Mode", About: "Search mode for requests using your API key.", Default: Agentic,
				Env: []string{"PARALLEL_SEARCH_MODE"}, Options: config.Options(
					config.Option{Value: Agentic, Title: "Agentic", About: "Concise results for iterative searches"},
					config.Option{Value: OneShot, Title: "Complete", About: "Detailed results for a single search"},
					config.Option{Value: Fast, Title: "Fast", About: "Lowest latency"},
				)},
			{Key: BaseURL, Title: "Address", About: "Parallel API base URL.", Help: "Override only when using a proxy.", Default: DefaultBaseURL,
				Env: []string{"PARALLEL_BASE_URL"}, Advanced: true},
			{Key: Headers, Title: "Headers", About: "Headers sent with every request to Parallel.",
				Help: "Use Name: value format. In environment variables, put each header on a separate line.", Default: []string{},
				Split: config.SplitLines, Env: []string{"PARALLEL_CUSTOM_HEADERS"}, Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "PARALLEL_API_KEY", Title: "Parallel"}}})
}
