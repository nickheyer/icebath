package speech

import "context"

// Recognizer describes a registered speech-to-text service.
type Recognizer struct {
	// Provider ID used in stt.provider.
	Name  string
	Title string
	About string
	// Short display label shown in voice requirements (for example, a service name or "command: name"); defaults to Title.
	Label string
	// Label logged when auto-selecting a cloud fallback because no local engine is installed.
	Detected string
	// Custom warning logged when stt.provider selects this recognizer and neither it nor its fallback is ready.
	Warning string
	// Info message logged when Fallback handles transcription instead.
	Instead string
	// Local indicates on-device execution without upload size limits or CAF conversion.
	Local bool
	// Program indicates a user-configured CLI command.
	Program bool
	// Cloud indicates a remote service eligible for pre-upload silence trimming.
	Cloud bool
	// Automatic selection priority when no local engine is available (lower wins; 0 disables auto-selection).
	Rank int
	// Missing returns why the recognizer cannot run with current settings, or empty if ready (must not install anything).
	Missing func(ctx context.Context, job *Job) string
	// Fallback recognizer name tried when this recognizer is selected but unavailable.
	Fallback string
	// Model resolves the transcription model from call hints and settings.
	Model func(job *Job, model string) string
	// Language returns a recognizer-specific language override, or empty to fall back to stt.language.
	Language func(job *Job) string
	// Prompt returns a recognizer-specific prompt hint override, or empty to fall back to stt.prompt.
	Prompt func(job *Job) string
	// Limit returns upload caps for model from provider metadata (overridden by learned refusals); nil if unrestricted.
	Limit      func(ctx context.Context, job *Job, model string) Limit
	Transcribe func(ctx context.Context, job *Job, path string, hints Hints) Transcript
	// Live opens a streaming transcription session, or nil for file-only recognizers.
	Live func(ctx context.Context, job *Job, hints Hints, partial func(string)) (Live, error)
	// Warm loads the recognizer's resident engine into the slot Transcribe reads and reports whether it was already loaded; nil when the
	// recognizer keeps nothing loaded between recordings.
	Warm func(ctx context.Context, job *Job, hints Hints) (Warmth, error)
	// Direct resolves the route a client may call itself with the profile's credentials, or nil when the recognizer only runs here.
	Direct func(ctx context.Context, job *Job) Route
	// Setup defines required keys, sign-in, packages, and system tools.
	Setup Setup
	// Settings lists further setting keys shown on the service's own page besides its section, such as a shared setting it reads.
	Settings []string
	// Choices defines selectable settings rendered on the Voice settings page.
	Choices []Choices
}

// Hints carries optional model, language, and prompt context for transcription.
type Hints struct {
	Model    string
	Language string
	Prompt   string
}

// Limit defines per-request upload caps for a transcription service.
type Limit struct {
	Bytes int64
	// Maximum audio duration in seconds (0 means unlimited).
	Seconds float64
	// Maximum trailing prompt characters accepted by the model (0 means unlimited).
	Prompt int
}

// Transcript represents the result of a transcription request.
type Transcript struct {
	Success bool   `json:"success"`
	Text    string `json:"transcript"`
	Error   string `json:"error,omitempty"`
	// Provider ID that handled the request.
	Provider string `json:"provider,omitempty"`
	// Indicates no speech was detected.
	NoSpeech bool `json:"no_speech,omitempty"`
	// Indicates all segments were filtered out by confidence/silence thresholds.
	Filtered bool `json:"filtered,omitempty"`
	// Count of chunks produced when splitting an oversized upload.
	Segments int `json:"segments,omitempty"`
	// Machine-readable error category when provider resolution failed.
	Kind string `json:"error_type,omitempty"`
}

// Failure constructs an unattributed error Transcript.
func Failure(message string) Transcript {
	return Transcript{Error: message}
}

// Failure constructs an error Transcript attributed to r.Name.
func (r Recognizer) Failure(message string) Transcript {
	return Transcript{Error: message, Provider: r.Name}
}

// Heard constructs a successful Transcript attributed to r.Name.
func (r Recognizer) Heard(text string) Transcript {
	return Transcript{Success: true, Text: text, Provider: r.Name}
}

// Live represents a streaming transcription session accepting 16 kHz mono PCM and returning a final Transcript on Finish.
type Live interface {
	Push(pcm []byte)
	// Finish signals end of audio and waits up to timeout seconds for the final transcript.
	Finish(timeout float64) Transcript
	Cancel()
}

// Endpointed is implemented by Live sessions that detect speaker end-of-speech via Ended.
type Endpointed interface {
	Live
	Ended() <-chan struct{}
}

// Missing returns why recognizer r cannot run with current job settings, or empty if ready.
func (j *Job) Missing(ctx context.Context, r Recognizer) string {
	return r.missing(ctx, j)
}

// missing checks whether recognizer r can run now.
func (r Recognizer) missing(ctx context.Context, job *Job) string {
	if r.Missing == nil {
		return ""
	}
	return r.Missing(ctx, job)
}
