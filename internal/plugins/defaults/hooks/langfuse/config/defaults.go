package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
)

// captures returns the available trace content capture options.
func captures() []config.Option {
	return []config.Option{
		{Value: CaptureMetadata, Title: "Metadata only", About: "Value types and sizes without content"},
		{Value: CaptureSanitized, Title: "Masked", About: "Mask keys, passwords, emails, and phone numbers"},
		{Value: CaptureFull, Title: "Full content", About: "Include all text, masking only your own keys"},
	}
}

func Register(cfg *config.Config) {
	// What a Langfuse public key looks like. Its secret keys have the shape of a generic sk- key.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `pk-lf-[A-Za-z0-9\-]{8,}`},
	}})
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Langfuse",
		About: "Export session traces",
		Group: config.GroupSessions,
		Order: 70,
		Domain: &config.Domain{
			Domain:  Key,
			Service: langfusev1connect.LangfuseServiceName,
			RPCs:    []string{"Status", "Watch", "Switch", "Test", "Flush"},
			Label:   "Langfuse",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Send traces", About: "Export session activity and content to your Langfuse project.",
				Help: "Sends prompts, replies, tool calls, and results to the URL below. Requires both keys and explicit enablement.", Default: false, Slash: "langfuse"},
			{Key: PublicKey, Title: "Public key", About: "Langfuse project public key, starting with pk-lf-.",
				Help: "Find both keys under Settings, API keys in your Langfuse project.", Default: "",
				Env: []string{"ICEBATH_LANGFUSE_PUBLIC_KEY", "LANGFUSE_PUBLIC_KEY"}, Private: true},
			{Key: SecretKey, Title: "Secret key", About: "Langfuse project secret key, starting with sk-lf-.", Default: "",
				Secret: true, Env: []string{"ICEBATH_LANGFUSE_SECRET_KEY", "LANGFUSE_SECRET_KEY"}},
			{Key: BaseURL, Title: "Address", About: "Langfuse server URL.",
				Help: "Defaults to Langfuse Cloud EU. Use https://us.cloud.langfuse.com for the US or your own server URL.", Default: DefaultBaseURL, Starts: []string{"http://", "https://"},
				Env: []string{"ICEBATH_LANGFUSE_BASE_URL", "LANGFUSE_BASE_URL", "LANGFUSE_HOST"}, Private: true},
			{Key: Capture, Title: "Content", About: "Content to include in traces.",
				Help: "Full content includes memory and file content sent to the model. Metadata only avoids sharing text with other project viewers.", Default: CaptureSanitized, Options: captures, Env: []string{"ICEBATH_LANGFUSE_CAPTURE"}},
			{Key: EndUser, Title: "Include user IDs", About: "Include chat sender user IDs in traces.",
				Help: "Enables grouping by user. IDs are sent to Langfuse without masking.", Default: false},
			{Key: SampleRate, Title: "Sample rate", About: "Fraction of answered messages to trace.",
				Default: 1.0, Counts: config.Share, Least: config.Num(0), Most: config.Num(1),
				Env: []string{"ICEBATH_LANGFUSE_SAMPLE_RATE", "LANGFUSE_SAMPLE_RATE"}, Advanced: true},
			{Key: Environment, Title: "Environment", About: "Environment label for traces.",
				Help: "Use lowercase letters, digits, dashes, and underscores.", Default: "default",
				Env: []string{"ICEBATH_LANGFUSE_ENV", "LANGFUSE_TRACING_ENVIRONMENT"}, Advanced: true},
			{Key: Release, Title: "Release", About: "Release label for traces.", Default: "", Empty: true,
				Env: []string{"ICEBATH_LANGFUSE_RELEASE", "LANGFUSE_RELEASE"}, Advanced: true},
			{Key: Media, Title: "Upload media", About: "Upload session images and videos to Langfuse.",
				Default: true, Env: []string{"LANGFUSE_MEDIA_UPLOAD_ENABLED"}, Advanced: true},
			{Key: MaxChars, Title: "Text limit", About: "Maximum characters per traced value before truncation.", Default: 12000,
				Counts: "characters", Least: config.Num(100), Env: []string{"ICEBATH_LANGFUSE_MAX_CHARS"}, Advanced: true},
			{Key: MaxDepth, Title: "Nesting limit", About: "Maximum nesting depth for arguments and results.", Default: 4,
				Counts: "levels", Least: config.Num(0), Env: []string{"ICEBATH_LANGFUSE_MAX_DEPTH"}, Advanced: true},
			{Key: Batch, Title: "Batch size", About: "Maximum observations per request.", Default: 512,
				Counts: "observations", Least: config.Num(1), Env: []string{"LANGFUSE_FLUSH_AT"}, Advanced: true},
			{Key: Interval, Title: "Flush interval", About: "Maximum wait before sending completed observations.",
				Default: 5 * time.Second, Min: config.Bound(100 * time.Millisecond), Env: []string{"LANGFUSE_FLUSH_INTERVAL"}, Advanced: true},
			{Key: Queue, Title: "Queue", About: "Maximum queued observations. New observations are dropped when full.", Default: 2048,
				Counts: "observations", Least: config.Num(10), Advanced: true},
			{Key: Timeout, Title: "Request timeout", About: "Maximum time for a Langfuse request.", Default: 5 * time.Second,
				Min: config.Bound(time.Second), Env: []string{"LANGFUSE_TIMEOUT"}, Advanced: true},
			{Key: Retry, Title: "Retry window", About: "How long to retry failed batches before discarding them.",
				Default: 10 * time.Minute, Min: config.Bound(0), Advanced: true},
			{Key: Verbose, Title: "Debug logging", About: "Log detailed tracing activity.", Default: false,
				Env: []string{"ICEBATH_LANGFUSE_DEBUG"}, Advanced: true},
		},
	}})
}
