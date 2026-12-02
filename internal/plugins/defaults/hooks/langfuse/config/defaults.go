package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What the traces may carry of what sessions say, as the settings offer it
func captures() []config.Option {
	return []config.Option{
		{Value: CaptureMetadata, Title: "Sizes only", About: "No text, only the kind and size of each value"},
		{Value: CaptureSanitized, Title: "Masked", About: "Text with keys, passwords, emails and phone numbers masked"},
		{Value: CaptureFull, Title: "Everything", About: "All text as it is, only your own keys masked"},
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Langfuse",
		About: "Traces of your sessions sent to your Langfuse project",
		Group: config.GroupSessions,
		Order: 70,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Send traces", About: "Send what your sessions say and do to your Langfuse project.",
				Help: "Prompts, replies, tool calls and their results leave this computer for the address below. Off until you set both keys " +
					"and turn it on.", Default: false, Slash: "langfuse"},
			{Key: PublicKey, Title: "Public key", About: "The public key of the Langfuse project, which starts with pk-lf-.",
				Help: "Both keys are under Settings, API keys of the project in Langfuse.", Default: "",
				Env: []string{"ICEBATH_LANGFUSE_PUBLIC_KEY", "LANGFUSE_PUBLIC_KEY"}},
			{Key: SecretKey, Title: "Secret key", About: "The secret key of the Langfuse project, which starts with sk-lf-.", Default: "",
				Secret: true, Env: []string{"ICEBATH_LANGFUSE_SECRET_KEY", "LANGFUSE_SECRET_KEY"}},
			{Key: BaseURL, Title: "Address", About: "The address of the Langfuse that the traces go to.",
				Help: "Langfuse Cloud in the EU by default. The US one is https://us.cloud.langfuse.com, and a Langfuse server of your own works " +
					"too.", Default: DefaultBaseURL, Starts: []string{"http://", "https://"},
				Env: []string{"ICEBATH_LANGFUSE_BASE_URL", "LANGFUSE_BASE_URL", "LANGFUSE_HOST"}},
			{Key: Capture, Title: "Content", About: "How much of what sessions say the traces carry.",
				Help: "Everything sends what memory and files put before the model too. For a project other people see, Sizes only is the " +
					"safest.", Default: CaptureSanitized, Options: captures, Env: []string{"ICEBATH_LANGFUSE_CAPTURE"}},
			{Key: EndUser, Title: "Name the sender", About: "Mark the trace of a chat app message with the id of the person who wrote it.",
				Help: "Langfuse then groups traces by person. The id goes to Langfuse as the chat app gives it, unmasked.", Default: false},
			{Key: SampleRate, Title: "Share traced", About: "How many of the messages answered are traced, as a share of them all.",
				Default: 1.0, Zero: "None", Counts: config.Share, Least: config.Num(0), Most: config.Num(1),
				Env: []string{"ICEBATH_LANGFUSE_SAMPLE_RATE", "LANGFUSE_SAMPLE_RATE"}, Advanced: true},
			{Key: Environment, Title: "Environment", About: "The environment the traces are marked with, such as production.",
				Help: "Lower case letters, digits, dashes and underscores, as Langfuse takes it.", Default: "", Zero: "Default",
				Env: []string{"ICEBATH_LANGFUSE_ENV", "LANGFUSE_TRACING_ENVIRONMENT"}, Advanced: true},
			{Key: Release, Title: "Release", About: "The release the traces are marked with, such as a version.",
				Help: "When it is not set, a commit that a CI variable of the profile names is used, such as GITHUB_SHA.", Default: "",
				Zero: "None", Env: []string{"ICEBATH_LANGFUSE_RELEASE", "LANGFUSE_RELEASE"}, Advanced: true},
			{Key: Media, Title: "Upload images", About: "Send the images and videos of sessions to the media storage of Langfuse.",
				Default: true, Env: []string{"LANGFUSE_MEDIA_UPLOAD_ENABLED"}, Advanced: true},
			{Key: MaxChars, Title: "Text limit", About: "The most text of one value that a trace carries before it is cut.", Default: 12000,
				Counts: "characters", Least: config.Num(100), Env: []string{"ICEBATH_LANGFUSE_MAX_CHARS"}, Advanced: true},
			{Key: MaxDepth, Title: "Nesting limit", About: "How deep nested arguments and results are kept before they are cut.", Default: 4,
				Zero: "Top level only", Counts: "levels", Least: config.Num(0), Env: []string{"ICEBATH_LANGFUSE_MAX_DEPTH"}, Advanced: true},
			{Key: Batch, Title: "Batch size", About: "The most observations that one request to Langfuse carries.", Default: 512,
				Counts: "observations", Least: config.Num(1), Env: []string{"LANGFUSE_FLUSH_AT"}, Advanced: true},
			{Key: Interval, Title: "Send every", About: "How long an observation that ended waits for others before they are sent.",
				Default: 5 * time.Second, Min: config.Bound(100 * time.Millisecond), Env: []string{"LANGFUSE_FLUSH_INTERVAL"}, Advanced: true},
			{Key: Queue, Title: "Queue", About: "The most observations that wait to be sent, newer ones dropped past it.", Default: 2048,
				Counts: "observations", Least: config.Num(10), Advanced: true},
			{Key: Timeout, Title: "Request time limit", About: "How long one request to Langfuse may take.", Default: 5 * time.Second,
				Min: config.Bound(time.Second), Env: []string{"LANGFUSE_TIMEOUT"}, Advanced: true},
			{Key: Retry, Title: "Retry for", About: "How long a batch that Langfuse did not take is tried again before it is dropped.",
				Default: 10 * time.Minute, Zero: "No retries", Min: config.Bound(0), Advanced: true},
			{Key: Verbose, Title: "Log each step", About: "Say each step of the tracing in the log.", Default: false,
				Env: []string{"ICEBATH_LANGFUSE_DEBUG"}, Advanced: true},
		},
	}})
}
