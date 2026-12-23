package compatible

import (
	"context"
	"fmt"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/speech"
)

// Wire shapes clients speak when they call an OpenAI-compatible audio service directly.
const (
	// WireTranscriptions is a multipart POST of the recording to {base}/audio/transcriptions with a bearer key.
	WireTranscriptions = "openai-multipart"
	// WireSpeech is a JSON POST of the text to {base}/audio/speech with a bearer key, answered with audio.
	WireSpeech = "openai-speech"
)

// Client builds a transcription client for an OpenAI-compatible service with the retries and per-request timeout the calling plugin's
// settings give, and headers sent with every request.
func Client(job *speech.Job, key, base string, retries int, timeout time.Duration, headers map[string]string) speech.OpenAI {
	return speech.OpenAI{Key: key, BaseURL: base, Retries: retries, Timeout: timeout, Env: job.Config.Getenv, Headers: headers}
}

// Hearing builds a direct client route to an OpenAI-compatible transcription service naming a model the service has proven, probed
// through client when no request proved it yet. A model the service refuses, or one that cannot be proven, relays through the server
// with the reason.
func Hearing(ctx context.Context, job *speech.Job, c Catalog, client speech.OpenAI, ask Ask) speech.Route {
	model, err := c.Proved(ctx, job, client, ask)
	if err != nil {
		return speech.Relay(err.Error())
	}
	return speech.Route{Direct: true, Wire: WireTranscriptions, BaseURL: c.Root(), Key: c.Bearer(), Model: model, Timeout: client.Timeout}
}

// Voicing builds a direct client route to an OpenAI-compatible speech service. A speed of 1 or less than 0 leaves the service default.
func Voicing(c Catalog, model, voice string, speed float64, extra map[string]any) speech.Route {
	route := speech.Route{Direct: true, Wire: WireSpeech, BaseURL: c.Root(), Key: c.Bearer(), Model: model, Voice: voice}
	if speed > 0 && speed != 1 {
		route.Speed = max(0.25, min(4, speed))
	}
	if len(extra) > 0 {
		route.Extra = make(map[string]string, len(extra))
		for name, value := range extra {
			route.Extra[name] = fmt.Sprint(value)
		}
	}
	return route
}

// Speaking returns a row filter for language, or nil when language is empty.
func Speaking(language string) func(speech.Row) bool {
	if language == "" {
		return nil
	}
	return func(row speech.Row) bool { return row.Speaks(language) }
}
