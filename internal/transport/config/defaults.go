package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// LocalStaleTimeoutEnv overrides LocalStaleTimeout.
const LocalStaleTimeoutEnv = "ICEBATH_LOCAL_STREAM_STALE_TIMEOUT"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Connections",
		About: "Time limits and retries for requests to providers",
		Group: config.GroupModels,
		Order: 50,
		Settings: []config.Setting{
			{Key: APITimeout, Title: "Request timeout", About: "Maximum time for a model request.",
				Help: "Provider-specific timeouts override this value.", Default: 1800 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: CallStaleTimeout, Title: "Response timeout", About: "Maximum wait for a non-streaming response.",
				Help: "Provider settings take precedence. Leave blank to calculate a timeout from the model and request, or set 0 to disable.", Default: time.Duration(0), Nullable: true, Min: config.Bound(0), Advanced: true},
			{Key: StreamStaleTimeout, Title: "Stream idle timeout", About: "Retry a streaming request after this much inactivity.",
				Help: "Leave blank to calculate a timeout, using Local idle timeout for local models, or set 0 to disable.", Default: time.Duration(0), Nullable: true, Min: config.Bound(0), Advanced: true},
			{Key: LocalStaleTimeout, Title: "Local idle timeout", About: "Maximum wait without output from a model on your local network.",
				Help: "An explicit Stream idle timeout overrides this value.", Default: 15 * time.Minute, Empty: true, Min: config.Bound(time.Second),
				Env: []string{LocalStaleTimeoutEnv}, Advanced: true},
			{Key: StreamMaxLifetime, Title: "Stream duration", About: "Maximum duration of a streaming reply.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(time.Second), Advanced: true},
			{Key: StreamReadTimeout, Title: "Stream read timeout", About: "Maximum wait for data from a stream connection.",
				Help:    "Leave blank to wait at least 2 minutes, or the Stream idle timeout if longer, or set 0 to disable. Local models use the full request timeout.",
				Default: time.Duration(0), Nullable: true, Min: config.Bound(0), Env: []string{StreamReadTimeoutEnv}, Advanced: true},
			{Key: StreamDrainTimeout, Title: "Stream close timeout", About: "Maximum time to keep a stream open after the final response.",
				Default: 2 * time.Second, Min: config.Bound(0), Advanced: true},
			{Key: StreamRetries, Title: "Stream retries", About: "Maximum retries for streams that fail before sending data.",
				Default: 2, Counts: "retries", Least: config.Num(0), Env: []string{StreamRetriesEnv}, Advanced: true},
			{Key: StaleGiveup, Title: "Stall limit", About: "Consecutive stalled streams before rejecting further session requests immediately.",
				Default: 5, Empty: true, Least: config.Num(1), Counts: "stalls", Env: []string{StaleGiveupEnv}, Advanced: true},
			{Key: DefaultHeaders, Title: "Extra headers", About: "Headers sent with every request to an OpenAI-style API.",
				Help: "Overrides built-in headers with the same name.", Default: map[string]any{}, Advanced: true,
				Entry: &config.Entry{Noun: "header", Name: "Header name", IgnoreCase: true, Fields: []config.Setting{
					{Title: "Value", About: "Header value.", Default: ""}}}},
			{Key: PromptCacheTTL, Title: "Prompt cache duration", About: "How long the provider caches request text.", Default: CacheAuto, Advanced: true,
				Options: config.Options(config.Option{Value: CacheShort, Title: "5 minutes"}, config.Option{Value: CacheLong, Title: "1 hour"},
					config.Option{Value: CacheAuto, Title: "Automatic", About: "5 minutes, then 1 hour once a paused chat's cache expires"},
					config.Option{Value: CacheOff, Title: "Off"})},
			{Key: ReasoningEcho, Title: "Echo reasoning", About: "Include earlier model reasoning in replayed messages.",
				Help: "Enable for a proxy or provider that requires prior reasoning on tool-call requests.", Default: false, Advanced: true},
		},
	}})
}
